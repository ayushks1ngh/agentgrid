# CLAUDE.md

Project: UPI-style payment network as Go microservices (switch core, PSP layer, sample banks), cloud-agnostic on Kubernetes, to be converted gradually to agentic operation.

- Read `docs/DECISIONS.md` before changing design; add an ADR for irreversible choices. Keep `docs/ARCHITECTURE.md` current.
- Language: Go. Contracts: protobuf + buf (ConnectRPC). Run `buf breaking` before changing `api/`.
- Invariants: idempotency on `txnId + msgId`; debit hold before credit; the switch never stores balances; timeouts become `DEEMED`, not errors; shard key lives in `txnId`.
- Agents never run in the authorisation path (ADR-007).
- Infrastructure sits behind ports; no core logic may depend on a cloud-specific service.
- Never commit secrets; add new config keys to `.env.example`.
- Log learnings in `docs/LEARNING/IMPLEMENTATION_LOG.md`.
- Commands: `make test`, `make race`, `make vet`, `make lint`, `make generate`, `make breaking`, `make up`, `make down`. Needs Go 1.23.0 (auto-fetched) and `buf` on PATH (`go install github.com/bufbuild/buf/cmd/buf@v1.47.2`).
- State changes go through `core/txnstate`; ids come from `core/txnid`. Change either only with an ADR.
- Plugins for `make generate`: `go install google.golang.org/protobuf/cmd/protoc-gen-go@v1.35.2 connectrpc.com/connect/cmd/protoc-gen-connect-go@v1.17.0`.
- Repo is `npci`, internal name OpenUPI; do not spend time on the naming.
- Bank calls must be idempotent per (txnId, msgId); a lost reply is DEEMED, never failed.
