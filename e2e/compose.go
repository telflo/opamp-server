//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// The Compose target's fixed values: compose.yaml's development values and
// the ports e2e/compose.e2e.yaml publishes.
const (
	composeProject      = "opamp-e2e"
	composeNetwork      = composeProject + "_default"
	composeAgentPort    = "51334"
	composeMgmtPort     = "51335"
	composePostgresPort = "55434"
	// compose.yaml's development management secret and Postgres password:
	// public, and refused by serve outside OPAMP_ALLOW_DEVELOPMENT_SECRETS.
	composeManagementSecret = "opamp-compose-development-management-secret-never-for-production"
	composePostgresPassword = "opamp-compose-postgres-development-password"
	// The agent endpoint as collectors on the project's network reach it.
	composeAgentURLForCollectors = "http://agent:51234/opamp/api/v1"
	// The collector image the suite builds from deploy/quickstart-collector,
	// tagged with its supervisor version (Compose.collectorImage).
	collectorRepository = "opamp-e2e-collector"
	// Every container the suite starts itself carries this label.
	suiteLabel = "opamp-e2e"
)

// Compose is the server deployed by compose.yaml and e2e/compose.e2e.yaml,
// as the Compose project opamp-e2e.
type Compose struct {
	Root string // the repository's root
	// TelemetryDir is where the trace sink writes spans.jsonl: the run
	// folder's telemetry/, made writable by the sink's user before Up.
	TelemetryDir string
	// StorageDir holds each collector's storage folder, mounted into it at
	// /e2e-storage (testdata/configs/good-storage.yaml).
	StorageDir string
	// SupervisorVersion is the opampsupervisor and otelcol-contrib version
	// the collectors run (SupervisorVersion).
	SupervisorVersion string
}

// collectorImage is the collector image built for c.SupervisorVersion.
func (c *Compose) collectorImage() string {
	return collectorRepository + ":" + c.SupervisorVersion
}

// The quick start Dockerfile's default supervisor version, and the shape of
// a version.
var (
	dockerfileVersion = regexp.MustCompile(`(?m)^ARG SUPERVISOR_VERSION=(\S+)$`)
	versionShape      = regexp.MustCompile(`^\d+\.\d+\.\d+$`)
)

// SupervisorVersion is the opampsupervisor and otelcol-contrib version the
// suite's collectors run: OPAMP_E2E_SUPERVISOR_VERSION (make e2e
// SUPERVISOR=...), else the quick start Dockerfile's SUPERVISOR_VERSION.
func SupervisorVersion(root string) (string, error) {
	v := os.Getenv("OPAMP_E2E_SUPERVISOR_VERSION")
	if v == "" {
		b, err := os.ReadFile(filepath.Join(root, "deploy", "quickstart-collector", "Dockerfile"))
		if err != nil {
			return "", err
		}
		m := dockerfileVersion.FindSubmatch(b)
		if m == nil {
			return "", fmt.Errorf("deploy/quickstart-collector/Dockerfile has no ARG SUPERVISOR_VERSION=<version>")
		}
		v = string(m[1])
	}
	if !versionShape.MatchString(v) {
		return "", fmt.Errorf("supervisor version %q isn't major.minor.patch", v)
	}
	return v, nil
}

func (c *Compose) env() []string {
	return append(os.Environ(),
		"OPAMP_AGENT_HOST_PORT="+composeAgentPort,
		"OPAMP_MANAGEMENT_HOST_PORT="+composeMgmtPort,
		"OPAMP_E2E_POSTGRES_PORT="+composePostgresPort,
		"OPAMP_E2E_TELEMETRY_DIR="+c.TelemetryDir,
	)
}

func (c *Compose) compose(ctx context.Context, args ...string) (string, error) {
	full := append([]string{"compose", "-p", composeProject,
		"-f", filepath.Join(c.Root, "compose.yaml"),
		"-f", filepath.Join(c.Root, "e2e", "compose.e2e.yaml")}, args...)
	return run(ctx, c.Root, c.env(), "docker", full...)
}

// ManagementURL is the management API's base, from the test process.
func (c *Compose) ManagementURL() string { return "http://127.0.0.1:" + composeMgmtPort }

// ManagementSecret is compose.yaml's development management secret.
func (c *Compose) ManagementSecret() string { return composeManagementSecret }

// AdminDatabaseURL is the Postgres superuser's URL to the server's
// database, published on the loopback.
func (c *Compose) AdminDatabaseURL() string {
	return "postgresql://postgres:" + composePostgresPassword + "@127.0.0.1:" + composePostgresPort + "/telflo_opamp_server"
}

// Clean removes what an earlier run of the suite left: the opamp-e2e
// project (its volumes included) and the collectors it labelled. Nothing
// else is touched.
func (c *Compose) Clean(ctx context.Context) error {
	if err := removeLabelledContainers(ctx); err != nil {
		return err
	}
	_, err := c.compose(ctx, "down", "-v", "--remove-orphans")
	return err
}

// Build builds the server's image (opamp-server:e2e) and the collector's,
// for c.SupervisorVersion.
func (c *Compose) Build(ctx context.Context) error {
	if _, err := c.compose(ctx, "build", "migrate"); err != nil {
		return err
	}
	_, err := run(ctx, c.Root, nil, "docker", "build", "-t", c.collectorImage(),
		"--build-arg", "SUPERVISOR_VERSION="+c.SupervisorVersion,
		filepath.Join(c.Root, "deploy", "quickstart-collector"))
	return err
}

// Up starts Postgres, the bootstrap, the migrations and both servers, and
// waits until both servers answer /ready.
func (c *Compose) Up(ctx context.Context) error {
	if _, err := c.compose(ctx, "up", "-d", "agent", "management"); err != nil {
		return err
	}
	for _, url := range []string{
		"http://127.0.0.1:" + composeAgentPort + "/ready",
		c.ManagementURL() + "/ready",
	} {
		if err := waitHTTP(ctx, url, 2*time.Minute); err != nil {
			return err
		}
	}
	return nil
}

// Down stops and removes the project and its volumes, and the collectors.
func (c *Compose) Down(ctx context.Context) error { return c.Clean(ctx) }

// CollectLogs writes each service's log and each collector's to dir.
func (c *Compose) CollectLogs(ctx context.Context, dir string) {
	for _, svc := range []string{"postgres", "bootstrap", "migrate", "agent", "management", "telemetry"} {
		out, _ := c.compose(ctx, "logs", "--no-color", "--timestamps", svc)
		_ = os.WriteFile(filepath.Join(dir, "server-"+svc+".log"), []byte(out), 0o644)
	}
	names, _ := run(ctx, "", nil, "docker", "ps", "-a", "--filter", "label="+suiteLabel, "--format", "{{.Names}}")
	for _, name := range strings.Fields(names) {
		out, _ := run(ctx, "", nil, "docker", "logs", "--timestamps", name)
		_ = os.WriteFile(filepath.Join(dir, name+".log"), []byte(out), 0o644)
	}
}

// Collector is a real collector: the quick start's image, the OpAMP
// supervisor running otelcol-contrib, in a container of its own.
type Collector struct {
	Name string
	// Storage is the host folder mounted into the collector at
	// /e2e-storage; StorageA is its a/, which good-storage.yaml needs.
	Storage string
	// healthURLs are the health_check ports a test configuration may open
	// (13133, 13134), by container port, as the test process reaches them:
	// each answers only while the collector runs a configuration that
	// opens it, so it shows which configuration really runs.
	healthURLs map[int]string
}

// markerPorts are the container ports the test configurations' health_check
// extensions use (testdata/configs).
var markerPorts = []int{13133, 13134}

// StartCollector runs a collector on the project's network that joins the
// group with the fleet's default token. The token reaches docker through its
// environment, never its command line. supervisorFile, when not empty, is a
// file under e2e/supervisor mounted over the image's supervisor.yaml.
func (c *Compose) StartCollector(ctx context.Context, name, token, groupID, supervisorFile string) (*Collector, error) {
	container := "opamp-e2e-" + name
	env := append(os.Environ(), "OPAMP_TOKEN="+token, "COLLECTOR_GROUP_ID="+groupID)
	storage := filepath.Join(c.StorageDir, container)
	if err := os.MkdirAll(filepath.Join(storage, "a"), 0o777); err != nil {
		return nil, err
	}
	for _, d := range []string{storage, filepath.Join(storage, "a")} {
		if err := os.Chmod(d, 0o777); err != nil {
			return nil, err
		}
	}
	args := []string{"run", "-d", "--name", container,
		"--label", suiteLabel + "=1", "--network", composeNetwork,
		"-e", "OPAMP_ENDPOINT=" + composeAgentURLForCollectors, "-e", "OPAMP_TOKEN", "-e", "COLLECTOR_GROUP_ID"}
	for _, p := range markerPorts {
		args = append(args, "-p", fmt.Sprintf("127.0.0.1::%d", p))
	}
	if supervisorFile != "" {
		args = append(args, "-v", filepath.Join(c.Root, "e2e", "supervisor", supervisorFile)+":/etc/opampsupervisor/supervisor.yaml:ro")
	}
	args = append(args, "-v", storage+":/e2e-storage")
	if _, err := run(ctx, "", env, "docker", append(args, c.collectorImage())...); err != nil {
		return nil, err
	}
	col := &Collector{Name: container, Storage: storage}
	if err := col.readPorts(ctx); err != nil {
		return nil, err
	}
	return col, nil
}

// StorageA is the folder good-storage.yaml's file_storage needs.
func (c *Collector) StorageA() string { return filepath.Join(c.Storage, "a") }

// readPorts reads the host ports Docker published the marker ports on: new
// ones each time the container starts.
func (c *Collector) readPorts(ctx context.Context) error {
	c.healthURLs = map[int]string{}
	for _, p := range markerPorts {
		out, err := run(ctx, "", nil, "docker", "port", c.Name, fmt.Sprintf("%d/tcp", p))
		if err != nil {
			return err
		}
		c.healthURLs[p] = "http://" + strings.TrimSpace(strings.Split(out, "\n")[0]) + "/"
	}
	return nil
}

// StopCollector stops the collector's container, keeping it (and its log)
// for the run's logs and for a look afterwards. Each test stops its own when
// it ends, so only one collector polls at a time: the agent endpoint's
// spans, which the tests count, don't name the collector.
func (c *Compose) StopCollector(ctx context.Context, col *Collector) error {
	_, err := run(ctx, "", nil, "docker", "stop", "-t", "5", col.Name)
	return err
}

// RestartCollector restarts the collector's container: the same container
// and file system, so the supervisor keeps its instance id and stored state,
// as a pod or service restart does. Docker publishes the marker ports on new
// host ports, so it reads them again.
func (c *Compose) RestartCollector(ctx context.Context, col *Collector) error {
	if _, err := run(ctx, "", nil, "docker", "restart", "-t", "5", col.Name); err != nil {
		return err
	}
	return col.readPorts(ctx)
}

// PauseCollector freezes the collector's container (docker pause): its
// processes stop where they are, so it doesn't poll, and resume with the
// same state, connections and ports on UnpauseCollector. Unlike a
// restart, a supervisor replays nothing from its stored state.
func (c *Compose) PauseCollector(ctx context.Context, col *Collector) error {
	_, err := run(ctx, "", nil, "docker", "pause", col.Name)
	return err
}

// UnpauseCollector resumes a container PauseCollector froze.
func (c *Compose) UnpauseCollector(ctx context.Context, col *Collector) error {
	_, err := run(ctx, "", nil, "docker", "unpause", col.Name)
	return err
}

// Healthy reports whether the health_check extension on the container port
// answers 200, and what it saw.
func (c *Collector) Healthy(port int) (bool, string) {
	url := c.healthURLs[port]
	client := http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		return false, fmt.Sprintf("%d: no answer (%s)", port, url)
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK, fmt.Sprintf("%d: answered %d (%s)", port, resp.StatusCode, url)
}

func removeLabelledContainers(ctx context.Context) error {
	ids, err := run(ctx, "", nil, "docker", "ps", "-aq", "--filter", "label="+suiteLabel)
	if err != nil || strings.TrimSpace(ids) == "" {
		return err
	}
	_, err = run(ctx, "", nil, "docker", append([]string{"rm", "-f"}, strings.Fields(ids)...)...)
	return err
}

func waitHTTP(ctx context.Context, url string, within time.Duration) error {
	deadline := time.Now().Add(within)
	client := http.Client{Timeout: 2 * time.Second}
	for {
		resp, err := client.Get(url)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s not ready after %s", url, within)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// run runs a command and returns its combined output; on failure the error
// carries the output's tail.
func run(ctx context.Context, dir string, env []string, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	if env != nil {
		cmd.Env = env
	}
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		tail := out.String()
		if len(tail) > 2000 {
			tail = tail[len(tail)-2000:]
		}
		return out.String(), fmt.Errorf("%s %s: %w\n%s", name, strings.Join(args, " "), err, tail)
	}
	return out.String(), nil
}
