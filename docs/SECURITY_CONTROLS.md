# Security controls checklist

`BUILD.md` P7.3. Grouped the way PCI DSS v4 requirements and SOC 2 common criteria are, and mapped to what exists in this repository, with the evidence a reviewer can check. **Status:** *Done* (built and tested), *Partial* (built, with a named gap), *Gap* (not built), *Operator* (outside the code: infrastructure, process or legal). Updated 2026-10-31.

Scope note: OpenUPI handles no card numbers. The UPI PIN is entered in the payer's app and checked by the payer's bank. The demo PSP holds a demo PIN in memory only. Most of PCI DSS's cardholder-data requirements therefore do not apply. The controls below are the ones a payment gateway is held to anyway.

## 1. Network and boundaries
| Control | Status | Evidence |
|---|---|---|
| Participants authenticate every call (signed messages, mutual TLS) | Done | ADR-023, `core/tlsx`, `api/connectsign`; `SIGN_REQUIRED` |
| The public ingress cannot reach protocol or operator routes | Done | `UIHandler` hides `/gw/ops/` and protocol paths; tests in ADR-063 and ADR-071 |
| A shop's custom domain serves only that shop's public pages | Done | ADR-066 `withDomains` allowlist, tests |
| Third-party apps' webhooks cannot reach private addresses | Done | ADR-078 dial guard; `TestTheAppWebhookClientRefusesLocalAddressesItself` |
| Default-deny egress, ingress TLS in Kubernetes | Partial | `platform/k8s/README.md`; HTTPS for shop domains is P5.1b |
| Browser pages: CSP, no framing, no referrer | Done | `pageHeaders`; consent page CSP (ADR-071) |

## 2. Secure configuration and secrets
| Control | Status | Evidence |
|---|---|---|
| No secret in the repository; config keys documented without values | Done | `.env.example`; CLAUDE.md rule |
| A daemon refuses to start on bad or ambiguous configuration | Done | `fatal()` in each `main`; `secretenv` refuses NAME plus NAME_FILE |
| Secrets delivered as files from a vault, never in the environment | Done (code) / Operator (vault) | ADR-078 `core/secretenv` in pspd, backofficed, agentd |
| Signing keys in a KMS or HSM | Gap | `docs/SECURITY.md` "Not done" |

## 3. Stored data
| Control | Status | Evidence |
|---|---|---|
| Passwords hashed (PBKDF2-SHA256, 600,000 iterations) | Done | `psp/authn/password.go` |
| API keys, app client secrets and session tokens stored only as hashes | Done | `KeySHA256`, `AppReg.SecretHash`, session digests |
| Authenticator secrets sealed (AES-GCM) | Done | ADR-039 |
| The PIN never stored, logged or returned | Done | `docs/SECURITY.md`; audit content test |
| The switch stores no balances | Done | invariant, CLAUDE.md |
| Logs and records hold no request bodies or payer addresses where not needed | Done | request log (ADR-063), MCP audit hashes arguments (ADR-077), support agent (ADR-076) |
| Retention periods and deletion | Gap | needs the privacy policy (P7.4) |

## 4. Access control
| Control | Status | Evidence |
|---|---|---|
| Two factors at every sign-in (password or Google, then authenticator or passkey) | Done | ADR-039, ADR-040, ADR-042 |
| Roles, deny by default, enforced and enumerated by test | Done | ADR-046 `TestEveryShopChangeRouteHasRoles` |
| Two people for large refunds | Done | ADR-047 |
| Scoped keys; every route has a scope decision (by test) | Done | ADR-055 `TestEveryRouteHasAScopeDecision` |
| Test and live data never mix, including across restarts | Done | ADR-048; `TestARestartKeepsWhatKindOfOrderItIs` |
| Agents never authorise; changes are proposals a person approves | Done | ADR-007, ADR-026, ADR-070, ADR-077 |
| Sessions expire (12 h absolute, 2 h idle), CSRF tokens, SameSite=Strict | Done | `psp/authn/service.go` |
| Sign-in attempts limited per address | Done | `authn` `Allow` |
| Per-key rate limits on the API | Gap | add before production traffic |

## 5. Logging and monitoring
| Control | Status | Evidence |
|---|---|---|
| Sign-in audit (who, factor, result, address) | Done | ADR-043 |
| Per-key request log with request ids | Partial | ADR-063; in memory, not kept across restarts |
| Agent and MCP calls audited before a proposing tool runs | Done | ADR-021, ADR-077 |
| Operator ledger is a hash chain that refuses updates and deletes | Done | `docs/SECURITY.md` |
| Central log storage, alerting, retention | Operator | P7.1/P7.2 |

## 6. Vulnerability management and testing
| Control | Status | Evidence |
|---|---|---|
| Vet, lint, tests with race checks, contract breaking-change checks | Done | `make vet lint test race breaking` |
| Mutation testing on guarding lines, recorded per ADR | Done | each ADR's "Checked" |
| Dependency vulnerability scanning (`govulncheck`) | Gap | not wired into CI yet |
| Penetration test | Planned | `docs/PENTEST_PLAN.md`; the test itself needs a staging environment (P7.1) |

## 7. Change management
| Control | Status | Evidence |
|---|---|---|
| Decisions recorded before irreversible changes | Done | `docs/DECISIONS.md` (ADR-001 onwards) |
| API changes checked for breaking changes | Done | `make breaking` (buf), OpenAPI-vs-routes test |
| Every change reviewed by a second person before release | Operator | branch protection on the hosting account |

## 8. Third parties
| Control | Status | Evidence |
|---|---|---|
| Webhooks signed (HMAC with timestamp), retried, deduplicable | Done | ADR-032 and later |
| Third-party apps get only approved scopes, revocable at once | Done | ADR-071 |
| Apps listed only after review | Done (gate) / Operator (policy) | ADR-071, P5.6b |
| Payment rails behind a port; live rails need licensed partners | Done (port) / Operator | ADR-069, P5.4b |

## 9. Incident response and continuity
| Control | Status | Evidence |
|---|---|---|
| Runbooks with two-person approval for disruptive steps | Done | ADR-027 |
| Public status page with operator notices | Done | ADR-063 |
| Backups, restore drill, a DR region | Gap | P7.2 (needs P7.1) |
| Incident response plan and contacts | Operator | to be written with the hosting setup |

## 10. People and legal
| Control | Status | Evidence |
|---|---|---|
| Privacy policy, terms, data processing agreements | Operator | P7.4 |
| Licence or licensed partner before real money | Operator | P7.4, FINISH E4 |
| Security awareness, background checks for staff with production access | Operator | — |

## The gaps to close before production, in order
1. Backups, restore drill and DR (P7.2), once there is a cloud account (P7.1).
2. Per-key API rate limits.
3. `govulncheck` in CI.
4. Persist the request log and send logs to central storage.
5. KMS-backed signing keys.
6. The penetration test (`docs/PENTEST_PLAN.md`) on staging, with findings fixed and retested.
