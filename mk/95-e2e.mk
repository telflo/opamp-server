# The end-to-end suite (e2e/README.md): the server deployed from this tree,
# real collectors beside it, every scenario narrated to stdout and to
# .e2e/runs/<time>-<target>/. Not a gate (not in CHECK_TARGETS): it needs
# Docker and takes minutes. Run it by hand.
#
#   make e2e                     every scenario, then everything removed
#   make e2e RUN=<regexp>        the scenarios go test -run matches
#   make e2e KEEP=1              leave the stack and collectors up to look around
#   make e2e SUPERVISOR=0.162.0  collectors on that opampsupervisor and
#                                otelcol-contrib version, not the quick start
#                                Dockerfile's (0.166.0); run both before a
#                                release

RUN ?=
KEEP ?=
SUPERVISOR ?=

.PHONY: e2e e2e-vet

e2e:
	@set -euo pipefail; \
	args=(-tags e2e -count=1 -v -timeout 3h); \
	if [ -n '$(RUN)' ]; then args+=(-run '$(RUN)'); fi; \
	OPAMP_E2E_KEEP='$(KEEP)' OPAMP_E2E_SUPERVISOR_VERSION='$(SUPERVISOR)' go test "$${args[@]}" ./e2e/

# The suite compiles and vets without Docker.
e2e-vet:
	go vet -tags e2e ./e2e/
