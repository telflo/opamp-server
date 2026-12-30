//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/google/uuid"
)

// API is the management API, authorized by the management secret.
type API struct {
	Base   string
	Secret string
	// CollectorVersion is the otelcol-contrib version a publication is
	// published for: the one the collectors run.
	CollectorVersion string
	client           http.Client
}

func (a *API) do(ctx context.Context, method, path string, body, into any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, a.Base+"/api/v1"+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+a.Secret)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("%s %s: %d %s", method, path, resp.StatusCode, raw)
	}
	if into != nil {
		return json.Unmarshal(raw, into)
	}
	return nil
}

// CreateOrganization registers a new organization and returns its id.
func (a *API) CreateOrganization(ctx context.Context, name string) (string, error) {
	id := uuid.NewString()
	return id, a.do(ctx, http.MethodPost, "/organizations", map[string]any{"id": id, "name": name}, nil)
}

// Fleet is a created fleet: its id, its Default group's, and its default
// token's bearer (a secret: never printed).
type Fleet struct {
	ID, DefaultGroupID, DefaultBearer string
}

// CreateFleet creates a server fleet with the rollback mode given.
func (a *API) CreateFleet(ctx context.Context, org, label, rollback string) (Fleet, error) {
	var reply struct {
		Fleet        struct{ ID string }
		DefaultGroup struct{ ID string }
		Tokens       struct {
			Default struct{ Bearer string }
		}
	}
	err := a.do(ctx, http.MethodPost, "/organizations/"+org+"/fleets", map[string]any{
		"label": label, "type": "server", "configRollback": rollback, "rotateExpiresAt": nil, "actor": nil,
	}, &reply)
	return Fleet{ID: reply.Fleet.ID, DefaultGroupID: reply.DefaultGroup.ID, DefaultBearer: reply.Tokens.Default.Bearer}, err
}

// SHA256 is the lowercase hex SHA-256 of b.
func SHA256(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// Publish publishes yaml as version number of the configuration, and
// returns the publication's id.
func (a *API) Publish(ctx context.Context, org, configurationID, configurationName string, number int, yaml []byte) (string, error) {
	var reply struct{ ID string }
	err := a.do(ctx, http.MethodPost, "/organizations/"+org+"/publications", map[string]any{
		"configuration": map[string]any{"id": configurationID, "name": configurationName},
		"version":       map[string]any{"id": uuid.NewString(), "number": number, "label": nil},
		"yaml":          string(yaml),
		"sha256":        SHA256(yaml),
		"publishedBy":   nil,
		"publishedAt":   time.Now().UTC().Format(time.RFC3339Nano),
		"collector":     map[string]any{"distribution": "otelcol-contrib", "version": a.CollectorVersion},
	}, &reply)
	return reply.ID, err
}

// AssignToGroup assigns the publication to the group.
func (a *API) AssignToGroup(ctx context.Context, org, fleet, group, publication string) error {
	return a.do(ctx, http.MethodPatch, "/organizations/"+org+"/fleets/"+fleet+"/groups/"+group,
		map[string]any{"assignedPublicationId": publication}, nil)
}

// CollectorView is the part of a collector's API resource the tests read.
type CollectorView struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Served *struct {
		SHA256 string `json:"sha256"`
		At     string `json:"at"`
	} `json:"served"`
	Effective *struct {
		SHA256 string  `json:"sha256"`
		Status string  `json:"status"`
		Error  *string `json:"error"`
		At     string  `json:"at"`
		// Publication is the published version it runs, or nil.
		Publication *struct {
			ID            string `json:"id"`
			Configuration struct {
				Name string `json:"name"`
			} `json:"configuration"`
			Version struct {
				Number int `json:"number"`
			} `json:"version"`
		} `json:"publication"`
	} `json:"effective"`
	Liveness string `json:"liveness"`
	Sync     string `json:"sync"`
}

// Collectors lists the fleet's collectors (its first page).
func (a *API) Collectors(ctx context.Context, org, fleet string) ([]CollectorView, error) {
	var reply struct{ Collectors []CollectorView }
	err := a.do(ctx, http.MethodGet, "/organizations/"+org+"/fleets/"+fleet+"/collectors", nil, &reply)
	return reply.Collectors, err
}

// CollectorError is one failure a collector reported.
type CollectorError struct {
	ReportedAt   time.Time `json:"reportedAt"`
	ConfigSHA256 *string   `json:"configSha256"`
	Message      string    `json:"message"`
}

// Errors lists the collector's reported failures, newest first.
func (a *API) Errors(ctx context.Context, org, fleet, collector string) ([]CollectorError, error) {
	var reply struct{ Errors []CollectorError }
	err := a.do(ctx, http.MethodGet, "/organizations/"+org+"/fleets/"+fleet+"/collectors/"+collector+"/errors", nil, &reply)
	return reply.Errors, err
}

// FleetSummary is a fleet's collectors counted by sync, as GET …/fleets/{f}
// answers them.
type FleetSummary struct {
	Collectors, InSync, Pending, RolledBack, Failed, Drifted, Unassigned int
}

// Summary reads the fleet's summary.
func (a *API) Summary(ctx context.Context, org, fleet string) (FleetSummary, error) {
	var reply struct{ Summary FleetSummary }
	err := a.do(ctx, http.MethodGet, "/organizations/"+org+"/fleets/"+fleet, nil, &reply)
	return reply.Summary, err
}

// Retry offers the collector's rolled-back or failed latest configuration
// again, as the next version of its history, and returns that version.
func (a *API) Retry(ctx context.Context, org, fleet, collector string) (int, error) {
	var reply struct{ Version int }
	err := a.do(ctx, http.MethodPost, "/organizations/"+org+"/fleets/"+fleet+"/collectors/"+collector+"/retry", nil, &reply)
	return reply.Version, err
}
