//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// The run's shared state, set up once by TestMain.
var (
	report *Report
	target *Compose
	api    *API
	db     *DB
	spans  *Spans
)

// TestMain deploys the server, runs the scenarios, collects the logs, and
// removes everything unless OPAMP_E2E_KEEP is set (then the stack stays up,
// and the stopped collectors stay, to look around).
func TestMain(m *testing.M) {
	os.Exit(runSuite(m))
}

func runSuite(m *testing.M) int {
	ctx := context.Background()
	root, err := filepath.Abs("..")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	if t := os.Getenv("OPAMP_E2E_TARGET"); t != "" && t != "compose" {
		fmt.Fprintf(os.Stderr, "e2e: target %q isn't built yet; only compose is\n", t)
		return 2
	}
	keep := os.Getenv("OPAMP_E2E_KEEP") != ""
	version, err := SupervisorVersion(root)
	if err != nil {
		fmt.Fprintln(os.Stderr, "e2e:", err)
		return 2
	}

	// The run folder and every test's header name the supervisor version.
	report, err = NewReport(root, "compose-"+version)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	defer report.Close()
	target = &Compose{Root: root, TelemetryDir: filepath.Join(report.Dir, "telemetry"), StorageDir: filepath.Join(report.Dir, "storage"),
		SupervisorVersion: version}
	// The trace sink runs as its image's user: the folder is open to it.
	if err := os.MkdirAll(target.TelemetryDir, 0o777); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	if err := os.Chmod(target.TelemetryDir, 0o777); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	spans = &Spans{Path: filepath.Join(target.TelemetryDir, "spans.jsonl")}

	report.Printf("=== e2e: target compose (Compose project %s), collectors on opampsupervisor and otelcol-contrib %s; run folder %s",
		composeProject, version, report.Dir)
	steps := []struct {
		what string
		fn   func(context.Context) error
	}{
		{"removing what an earlier run left (the opamp-e2e project and its collectors)", target.Clean},
		{"building opamp-server:e2e from this tree, and the collector image " + target.collectorImage(), target.Build},
		{"starting Postgres, the bootstrap, the migrations and both servers", target.Up},
	}
	for _, s := range steps {
		started := time.Now()
		report.Printf("SUITE            %s", s.what)
		if err := s.fn(ctx); err != nil {
			report.Printf("                 FAIL: %v", err)
			target.CollectLogs(ctx, filepath.Join(report.Dir, "logs"))
			return 1
		}
		report.Printf("                 ok %.1fs", time.Since(started).Seconds())
	}
	api = &API{Base: target.ManagementURL(), Secret: target.ManagementSecret(), CollectorVersion: version}
	db, err = OpenDB(ctx, target.AdminDatabaseURL())
	if err != nil {
		report.Printf("SUITE            connecting to Postgres: FAIL: %v", err)
		return 1
	}
	report.Printf("SUITE            management API %s; agent endpoint http://127.0.0.1:%s", target.ManagementURL(), composeAgentPort)
	report.Printf("SUITE            database (superuser): %s", target.AdminDatabaseURL())

	code := m.Run()

	db.Close(ctx)
	target.CollectLogs(ctx, filepath.Join(report.Dir, "logs"))
	report.Printf("")
	report.Printf("=== e2e: logs in %s", filepath.Join(report.Dir, "logs"))
	if keep {
		report.Printf("=== e2e: OPAMP_E2E_KEEP is set: the stack is still running. Each test stopped its collector")
		report.Printf("    when it ended (only one polls at a time); docker start <container> restarts one.")
		report.Printf("    database: %s", target.AdminDatabaseURL())
		report.Printf("    remove:   docker compose -p %s down -v && docker rm -f $(docker ps -aq --filter label=%s)", composeProject, suiteLabel)
		return code
	}
	if err := target.Down(ctx); err != nil {
		report.Printf("=== e2e: removing the stack failed: %v", err)
		if code == 0 {
			code = 1
		}
	}
	return code
}

// startCollector starts a collector for the test (StartCollector) and stops
// it when the test ends (StopCollector).
func startCollector(ctx context.Context, t *testing.T, name, token, groupID, supervisorFile string) (*Collector, error) {
	t.Helper()
	col, err := target.StartCollector(ctx, name, token, groupID, supervisorFile)
	if err != nil {
		return nil, err
	}
	t.Cleanup(func() { _ = target.StopCollector(context.Background(), col) })
	return col, nil
}
