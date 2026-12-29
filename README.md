# Mango MDU Service

A repo-ready foundation for the Mango Cloud MDU backend service in the OpenWiFi environment. This service is intended to evolve into the MDU orchestration layer that integrates with OWSEC and PROV.

---

## Folder Structure

```text
├── .github/
│   └── workflows/
│       └── ci.yaml              # Continuous Integration workflow configuration
├── cmd/
│   └── main.go                  # Boilerplate entrypoint (Config load, Logger init, runs App, OS signals)
├── db/
│   └── schema/                  # SQL schema migrations directory
│       └── 0001_initial.sql     # Reserved migration baseline for approved MDU-owned schema
├── docs/                        # Specifications and API contracts
│   ├── openapi.yaml             # OpenAPI (Swagger) API definition (master draft)
│   └── phase-1/                 # Phase 1 specification and workflow documents
│       ├── spec.md              # Phase 1 specification
│       ├── mango-mdu-openapi.yaml # Phase 1 OpenAPI API contract (authoritative for Phase 1)
│       ├── phase-1-workflow.md  # Phase 1 runtime workflow description
│       └── testcases.md         # Phase 1 test case matrix
├── configs/                     # Configurations for development/testing
│   └── local-dev.env            # Env configuration for local running (outside Docker)
├── deployments/                 # Deployment-related configurations
│   └── docker-compose/
│       ├── mango-mdu-service.env # Env template for Docker Compose execution
│       └── docker-compose.yaml  # Docker Compose deployment integration template
├── external/                    # Third-party API client integration wrappers
│   └── README.md                # Developer guide for external adapters
├── internal/
│   ├── app/                     # Application wiring and dependency injection
│   │   └── app.go               # Dynamic struct creation, DB pool, and module boot
│   ├── config/                  # caarlos0/env environment parsing
│   ├── db/                      # Connection pool (pgxpool) & migration engine
│   ├── http/                    # Routing, middleware, and Dual TLS engine
│   ├── models/                  # Domain-level request/response model package
│   └── services/                # Business logic service package
├── .dockerignore                # Exclusions for Docker build context
├── .gitignore                   # Exclusions for Git repository
├── Dockerfile                   # Multi-stage production container configuration
├── Makefile                     # Build, run, test, and containerize commands
├── README.md                    # This developer guide
```

---

## OpenAPI Contract Versioning

Because the MDU service is implemented phase-wise, each phase maintains its own dedicated and authoritative OpenAPI specification under `docs/phase-<N>/`. **Reviewers and implementers should refer to the phase-specific active contract (e.g., `docs/phase-1/mango-mdu-openapi.yaml`) as the source of truth for active development before referencing the top-level master draft `docs/openapi.yaml`.**

* **Phase 1 Active Contract:** `docs/phase-1/mango-mdu-openapi.yaml` is the authoritative contract for Phase 1 development, testing, and reviews. Note that this file intentionally defines only the public interface (port `16010`) to prevent exposing internal infrastructure in the client-facing specification. For the complete runtime route and authentication coverage—including private-port support routes—reviewers should refer to the **Runtime Surface** section below and the Phase 1 specification (`docs/phase-1/spec.md`).
* **Master Draft Contract:** The top-level `docs/openapi.yaml` acts as a master draft encompassing multi-phase proposals.
* **Alignment Strategy:** As each phase's implementation is completed and validated, the master draft `docs/openapi.yaml` will be aligned to match the finalized contract of that phase. Currently, the phase-specific OpenAPI spec takes priority for the code in that phase.

---

## Runtime Surface

The current checked-in runtime baseline exposes the operational support surface across two distinct port interfaces:

- **Public TLS Interface (Port `16010`):** Exposes `/livez` (unauthenticated) and `/api/v1/system` (requires standard `bearerAuth`). These public endpoints are formally documented in the authoritative Phase 1 OpenAPI contract (`docs/phase-1/mango-mdu-openapi.yaml`).
- **Private TLS Interface (Port `17010`):** Exposes `/livez` (unauthenticated) and `/api/v1/system` (requires the approved internal authentication model handled by the private interface `AuthHandler` middleware). These internal/private version endpoints are kept internal and are intentionally omitted from the client-facing OpenAPI spec.

For full details on this multi-mode route and authentication rule, see `docs/phase-1/spec.md`. The MDU-specific Mango-facing `/api/v1/*` business APIs described in the Phase 1 docs are not yet implemented in this branch.

---

## Subsystem logging

Set the startup default with `LOG_LEVEL`. Override individual subsystems with
`LOG_SUBSYSTEM_LEVELS`, for example `dashboard=debug,property=debug,owgw=warn`.
Use `LOG_FORMAT=text` or `LOG_FORMAT=json` to configure structured output.

Send an authenticated `POST /api/v1/system` to the MDU instance you want to
inspect. Use `{"command":"getsubsystemnames"}` to discover tags,
`{"command":"getloglevels"}` to read effective subsystem levels, and
`{"command":"getloglevelnames"}` to list supported levels.

```json
{
  "command": "setloglevel",
  "subsystems": [
    {"tag": "dashboard", "value": "debug"},
    {"tag": "property", "value": "debug"}
  ]
}
```

Use the exact tags returned by discovery or the special tag `all` for all
registered subsystems. Updates take effect in the receiving process. A process
restart reapplies its startup environment. Repeat the command per replica when
debugging requests that can land on multiple instances.

For dashboard or property requests, start with the relevant subsystem and
correlate with `server`, `owprov`, or `owgw` using `request_id`. The
`kafka-events`, `event-hub`, and `event-stream` subsystems cover event
ingestion, subscription routing, and WebSocket delivery. Event debugging can
emit records per device message, so restore the prior levels when finished.

## Local Development (Outside Docker)

### Prerequisites
* Go 1.25+ installed
* PostgreSQL and Kafka running (or forwarded to `localhost`)

### Steps
1. Start the service locally:
   ```bash
   make run
   ```
   *(Note: The Makefile will automatically generate self-signed TLS certificates under `./certs/` if they do not exist).*

2. Alternatively, you can run it manually:
   ```bash
   # Make sure self-signed certs exist first
   make certs
   # Run with sourced configurations
   source configs/local-dev.env && go run ./cmd
   ```

---

## Docker Integration

### 1. Build the Image
```bash
make docker-build
```

### 2. Integrate with Mango Cloud Compose Stack
1. Copy the checked-in environment template into your deployment compose directory:
   ```bash
   cp deployments/docker-compose/mango-mdu-service.env /path_to/mango-cloud-deployment/docker-compose/
   ```

2. Paste the service block from `deployments/docker-compose/docker-compose.yaml` inside the `services:` block of your deployment's `docker-compose.yml`.

3. Re-launch the compose deployment:
   ```bash
   docker compose up -d --build mango-mdu-service
   ```

---

## Database Migrations
Migrations are managed dynamically. When the service boots up:
1. It validates the database connection.
2. It verifies the presence of the `schema_migrations` tracking table.
3. It scans the `db/schema/` directory for `.sql` files.
4. Any SQL files that have not been registered are executed sequentially in individual SQL transactions.
5. If a migration fails, the transaction is rolled back and the service blocks startup to prevent running on a broken schema.
