# glab-api

Backend HTTP API for the **g-lab** Kubernetes lab simulator platform (designed for GKE Autopilot).

## Endpoints

| Method | Path | Auth | Description |
| --- | --- | --- | --- |
| `GET` | `/healthz` | Public | Liveness and readiness probe |
| `GET` | `/api/v1/labs` | Public | List available lab scenarios (stub catalog) |
| `POST` | `/api/v1/labs` | Bearer JWT (stub) | Request a new `LabSession` (returns `202 Accepted` stub) |

## Local Development

```bash
make test
make lint
make run
# In another shell:
curl http://localhost:8080/healthz
curl http://localhost:8080/api/v1/labs
```

## Container Image

Built as a static Go binary on `gcr.io/distroless/static-debian12:nonroot` (UID `65532`, read-only root filesystem compatible, fits GKE Autopilot Pod Security Standards `restricted`).

## CI/CD & Branching Model

- **Branching:** Trunk-based (`main` protected, short-lived `feat/*`, `fix/*`, `chore/*`, squash merge only, Conventional Commits). See [docs/branching.md](docs/branching.md).
- **CI (PR):** Conventional Commit PR title check, `gofmt` + `go vet` + `go test -race`, Docker build (no push), Trivy vulnerability scan.
- **CI (main / release tag):** Authenticates to GCP via GitHub OIDC Workload Identity Federation (no JSON keys) and pushes `sha-<short>` + `main` (or `vX.Y.Z`) to Google Artifact Registry.
- **CD (GitOps):** Updates the image tag in `hungtran84/g-lab` (`gitops/apps/dev/glab-api/kustomization.yaml`) when `GLAB_GITOPS_TOKEN` is configured, and Argo CD syncs the deployment to `glab-dev`.
