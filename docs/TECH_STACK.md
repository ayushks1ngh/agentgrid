# Tech Stack

Principle: every infrastructure dependency sits behind a port (interface) in the domain core, so each choice below is replaceable. The stack is cloud-agnostic: it runs on Kubernetes on AWS (EKS) or Azure (AKS).

## Backend
| Concern | Choice | Notes |
|---|---|---|
| Language | Go 1.23+ | One language for switch, PSP and bank services. Go workspace (`go.work`) monorepo. |
| RPC / API | Protobuf + buf, ConnectRPC (`connect-go`) | One definition serves gRPC, gRPC-Web and JSON over HTTP. Edge messages are signed. |
| DB access | pgx + sqlc | Typed SQL, no ORM. Migrations with Atlas or goose. |
| Config / DI | Plain constructor injection, typed config | No reflection-based frameworks. |
| Rules | CEL (`cel-go`), OPA (embedded) for authorisation | Rules are versioned data in the control plane. |
| Boundaries | `golangci-lint` + depguard / arch rules | Cross-module imports fail CI. |

## Data and messaging
| Concern | Choice | Portable options |
|---|---|---|
| Primary DB | PostgreSQL, HA, synchronous replication across zones | CloudNativePG operator, or RDS/Aurora PostgreSQL, or Azure Database for PostgreSQL |
| Events | Kafka with Schema Registry, `franz-go` client | Strimzi, MSK, or Azure Event Hubs (Kafka endpoint) |
| Cache / idempotency | Redis or Valkey | ElastiCache, Azure Cache for Redis |
| Object store | S3 API behind a port (`gocloud.dev`) | S3, Azure Blob |
| Long-running workflows | Temporal (Go SDK) | Self-hosted or Temporal Cloud |

## Security
- mTLS everywhere, SPIFFE/SPIRE workload identity, service mesh (Istio or Linkerd)
- HSM via PKCS#11 (SoftHSM in dev), Vault for secrets, KMS adapters for AWS KMS and Azure Key Vault
- Envelope and field-level encryption; tokenised account identifiers; no PII in logs
- Signed images (cosign), SBOMs, SLSA provenance, dependency and secret scanning

## Platform
- Kubernetes; Terraform or OpenTofu with one module set per cloud
- Argo CD (GitOps), Argo Rollouts (canary)
- Autoscaling: HPA, KEDA on Kafka lag, Karpenter or cluster autoscaler
- Docker Compose for local development

## Observability
OpenTelemetry, Prometheus, Grafana, Loki, Tempo. The trace id equals the txn id. SLO-based alerting.

## Frontend
React + TypeScript + Vite for admin console, demo TPAP and merchant simulator.

## Quality
Testcontainers (`testcontainers-go`), Pact, k6, Toxiproxy, chaos experiments, `buf breaking` as a merge gate, golden-case evals for agents.

## Agent plane (phase A1+)
Agent runtime (Claude Agent SDK), MCP tool servers generated from protobuf contracts, provider-agnostic model gateway, case management on Temporal, pgvector knowledge store, eval harness.
