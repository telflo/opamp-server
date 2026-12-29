//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// Enrollment checks a new collector's rollback claim (the non-identifying
// attribute telflo.automatic_config_rollback, which a supervisor that rolls
// back itself carries) against its fleet's mode (docs/STATE_MODEL.md): only
// a supervisor_rollback fleet takes the claim, and only it requires it. Every
// combination of mode and claim, one collector at a time.
func Test19_SignIn_RollbackClaimMustMatchFleetMode(t *testing.T) {
	ctx := context.Background()
	s := NewScenario(t, report,
		"A new collector joins only a fleet whose rollback mode matches its supervisor's claim: one\n"+
			"that rolls back itself joins only a supervisor_rollback fleet, any other only a\n"+
			"telflo_rollback or no_rollback fleet. A mismatch is refused (403 rollback_mode_mismatch)\n"+
			"and never enrolled.",
		"enrollment: the rollback claim against the fleet's mode, all six combinations")

	var org string
	fleets := map[string]Fleet{}
	modes := []string{"telflo_rollback", "no_rollback", "supervisor_rollback"}
	s.Setup("an organization and one fleet of each mode", func() (string, error) {
		var err error
		if org, err = api.CreateOrganization(ctx, "e2e "+t.Name()); err != nil {
			return "", err
		}
		seen := "organization " + org
		for _, m := range modes {
			f, err := api.CreateFleet(ctx, org, m, m)
			if err != nil {
				return seen, err
			}
			fleets[m] = f
			seen += fmt.Sprintf("\n%s fleet %s", m, f.ID)
		}
		return seen, nil
	})

	kinds := []struct{ name, file, says string }{
		{"plain", "", "a supervisor without its own rollback (no claim)"},
		{"self-rollback", "supervisor-rollback.yaml", "a supervisor that rolls back itself (claims telflo.automatic_config_rollback)"},
	}
	for _, m := range modes {
		for _, k := range kinds {
			admitted := (m == "supervisor_rollback") == (k.file != "")
			f := fleets[m]
			var col *Collector
			var before int
			known := map[string]bool{}
			started := time.Now()
			s.Action(fmt.Sprintf("starting %s in the %s fleet", k.says, m), func() (string, error) {
				cs, err := api.Collectors(ctx, org, f.ID)
				if err != nil {
					return "", err
				}
				before = len(cs)
				for _, c := range cs {
					known[c.ID] = true
				}
				col, err = startCollector(ctx, t, "sign-in-"+m+"-"+k.name, f.DefaultBearer, f.DefaultGroupID, k.file)
				if err != nil {
					return "", err
				}
				return "container " + col.Name, nil
			})
			if admitted {
				s.Verify("it is enrolled: one more collector in the fleet, online", time.Minute, func() (string, error) {
					cs, err := api.Collectors(ctx, org, f.ID)
					if err != nil {
						return "", err
					}
					if len(cs) != before+1 {
						return fmt.Sprintf("%d collectors in the fleet, %d before", len(cs), before), fmt.Errorf("not enrolled yet")
					}
					for _, c := range cs {
						if !known[c.ID] {
							if c.Liveness != "online" {
								return describe(c, nil), fmt.Errorf("the new collector isn't online")
							}
							return describe(c, nil), nil
						}
					}
					return fmt.Sprintf("%d collectors", len(cs)), fmt.Errorf("no new collector")
				})
			} else {
				s.Verify("it is refused (403 rollback_mode_mismatch) and never enrolled: no collector added to the fleet", time.Minute, func() (string, error) {
					_, refused, polls, err := firstPoll(started, "rollback_mode_mismatch")
					if err != nil {
						return "", err
					}
					if !refused {
						return polls, fmt.Errorf("no rollback_mode_mismatch poll yet")
					}
					cs, err := api.Collectors(ctx, org, f.ID)
					if err != nil {
						return polls, err
					}
					if len(cs) != before {
						return polls, fmt.Errorf("%d collectors in the fleet, %d before: it was enrolled", len(cs), before)
					}
					return polls + fmt.Sprintf("\nthe fleet still has %d collectors", before), nil
				})
			}
			s.Action("stopping it", func() (string, error) {
				return "", target.StopCollector(ctx, col)
			})
		}
	}
}
