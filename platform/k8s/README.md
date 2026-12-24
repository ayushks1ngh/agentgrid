# Kubernetes

Kustomize manifests for the whole network, with two cells and a cell router.

```
base/        banks, PSP, cell router, back office, Kafka (Redpanda) and the back office's Postgres, network policies
cell/        one cell: a switch, its own Postgres, its own audit volume (a template)
cells/cell-N one copy of the template with its number, names and secret references
overlays/dev both cells, with throwaway development secrets
```

## Use (local k3d cluster)
```sh
make k8s-render        # print the manifests (needs kubectl only)
make k8s-up            # build images, import them into k3d, apply, wait
make k8s-down          # delete the namespace
make k8s-check         # policy tests on the rendered manifests (also run by make test)
```
`k8s-up` uses the kube context named by `K8S_CONTEXT` if set, and the k3d cluster `K3D_CLUSTER` (default `dev-cluster`). To leave your own cluster alone, create one for the purpose and pass both:
```sh
k3d cluster create openupi-test --agents 0 --no-lb --kubeconfig-switch-context=false
K8S_CONTEXT=k3d-openupi-test K3D_CLUSTER=openupi-test make k8s-up
```
Then `kubectl -n openupi port-forward svc/psp-alpha 19000:9000` and `svc/backoffice 18091:8090`.

## What the policy tests enforce (`platform/k8s/policy_test.go`)
Every container has a pinned image tag, resource requests and limits, and readiness and liveness probes. Application workloads run as non-root with no privilege escalation, a read-only root filesystem, all capabilities dropped and the default seccomp profile. No token, password, PIN or database URL is a literal in a workload. Secrets exist only in the overlay, never in the base or a cell. Every referenced secret, ConfigMap and volume claim exists. Each cell has its own number, database secret and audit volume. The router serves exactly the cells that exist and the PSP spreads over exactly those and talks only to the router. Switches run two replicas per cell and only because their audit chain, risk counters and outbox are in the cell's database (no persistent volume, rolling updates, a disruption budget); everything else runs one replica. Every Service selects real pods, there is a default-deny ingress policy, and only the ingress controller may reach the PSP and the console.

## What was verified by running it
Deployed to a throwaway k3d cluster: all pods started with **zero restarts**, payments through the PSP and router landed in the two cells' separate databases, the back office saw them all, and a probe pod was **blocked** from each database, bank, switch, Kafka and the router while the two entry points stayed reachable. Starting up exposed a real defect (services exiting because their database was not ready yet); the stores now retry the first connection for up to 60 seconds.

## Replicas and what was tried (two switches per cell)
Deployed to a throwaway k3d cluster with four switch pods: a payer's payments always reached the same cell; nine rapid payments from one payer, spread by a Service over two replicas, were limited exactly as the rule says (5 per minute, not 5 per replica); each cell's audit chain verified from its own database with `auditctl`; and with a switch pod deleted after the 25th of 80 payments, all 80 succeeded, the database held exactly 80 rows for them, and the chain still verified. A graceful deletion only: a hard kill or node loss was not tried. Rules reach pods through a ConfigMap, which Kubernetes propagates slowly (about a minute or more), then the switch's own 15 s reload: during that window replicas can briefly run different rule versions, which showed up in one run as declines from a pod still on the old rules.

## Start-up probes (found by deploying)
On a first deploy, pods died at exactly 60 seconds with exit code 2 and no log. The services wait up to two minutes (`DB_CONNECT_TIMEOUT`, `TEMPORAL_CONNECT_TIMEOUT`) for their database or Temporal, but do not listen while they wait, so the 60-second liveness probe killed them for being unhealthy. Every application workload now has a startup probe that allows five minutes; the liveness probe only applies once it passes. A policy test requires a startup probe longer than the services' own wait, and a database kept away for 95 seconds while a switch started left it waiting, with no restart.

## Temporal (development server)
`base/temporal.yaml` is one pinned Temporal node with its file database on a volume, standing in for a cluster or Temporal Cloud. The switches and the back office use it (`WORKFLOW_ENGINE=temporal`, `TEMPORAL_ADDRESS=temporal:7233`); only they can reach it (network policy). The back office serves the queue `openupi-backoffice` and each cell the queue `openupi-switch-<cell>`. Verified on a throwaway cluster: schedules registered and running, workers connected on all three queues, a stranger pod blocked.

## Hardening: egress, ingress with TLS, backups
- **Egress is denied by default** (`base/networkpolicies-egress.yaml`). Only DNS and the exact paths the services use are open: PSP to router, router to switches, a switch to the banks, the PSPs, its own cell's database, Kafka and Temporal, the back office to the same plus its own database, and each backup job to its own database. Nothing can reach the internet. A test evaluates the rendered policies for every pair of pods and every port and requires that egress and ingress agree, so a path is open at both ends or closed.
- **Entry points** are reachable only through the ingress controller's namespace (and the PSP from the switches and back office, which call it back). Nothing is open to every pod. If your ingress controller runs in a namespace not listed in `psp-from-ingress-and-callers` and `console-from-ingress`, add it.
- **Ingress** (`base/ingress.yaml`): TLS for `pay.openupi.example` and `console.openupi.example`, serving the PSP and the console only. The certificate is the Secret `entry-tls`, which is **not in the repository**: a test fails if a TLS secret is rendered. `make k8s-up` makes a development one in `platform/k8s/.dev-tls` (ignored by git) and creates the secret; production uses cert-manager or a secret manager. The class is set per overlay (the dev overlay uses traefik, which k3s ships).
- **Backups** (`cell/backup.yaml`, `base/backup-backoffice.yaml`): a CronJob per database every six hours takes a `pg_dump`, restores it into a scratch database, and compares the tables and row counts with the live database before keeping the file (eight dumps are kept, on their own volume). `make k8s-backup-now` runs all three once. A dump is only kept if it restored. Not covered: copying dumps off the cluster, point-in-time recovery, Kafka and Temporal data, and an automated restore into production (restoring is `pg_restore` from the volume, by a person).
- **Verified on a throwaway k3d cluster** (with a mapped load balancer port): everything rolled out; payments, a collect (the switch's callback to the PSP) and the back office's view all worked through the policies and through the TLS ingress; a client with the wrong CA was refused; a pod labelled as the PSP could reach only the router, not a switch, database, bank, Kafka or the internet (1.1.1.1, 8.8.8.8); a pod in another namespace could reach none of the entry points; all three backups ran and restored. The first backup run found a race: a new pod's network policy takes a few seconds to reach its node, so the dump got "connection refused"; the job now waits for its database for up to a minute.
- Cold-start restarts of the switches and back office (two or three each while Postgres images pulled) happened again on this first deploy, the same behaviour as before and still not eliminated: the pods wait two minutes for a database whose Service has no DNS record until it is ready.

## Signing and mutual TLS between services (ADR-023)
Every participant call inside the cluster is mutually authenticated and signed. Each of the PSP, the banks, the two switches and the back office has its own certificate and Ed25519 key (the router has a certificate but no key: it forwards bytes untouched), from one internal CA. They arrive as Secrets that are **not in the repository**: `identity-<service>` (certificate, key, CA, signing key) and `sign-keyring` (public keys and who may call what). `make k8s-up` makes development ones (`make k8s-identity`, kept in `platform/k8s/.dev-identity`, git-ignored); production supplies them from its PKI and a KMS the same way. All participant URLs are `https://`. A TLS server asks for a client certificate and requires one only for `/openupi.` paths, so probes (which carry none) work on HTTPS and are configured as such. The PSP's payer page and API moved to a second, plain port (9001, `PSP_UI_ADDR`) with no protocol endpoints, which is what the ingress reaches; its participant port (9000) is open only to the switches and the back office. The back office's console is plain and unchanged (it only signs and presents a certificate on its own calls). The namespace and the Secrets are created before the workloads so nothing starts without its identity.

Verified on a throwaway k3d cluster: all pods up with zero restarts; a payment through the ingress, router, switch and both banks succeeded; a collect completed its callback from the switch to the PSP over mutual TLS; every service logged that signing and mutual TLS are on; a pod in a permitted role without a certificate got 200 on `/healthz` and 401 on a protocol call, and plain HTTP to the TLS port got 400. Policy tests (`identity_test.go`) require each participant to mount its own identity and no other, signing participants to mount the key ring and the router not to, every participant URL to be `https`, probes to speak the protocol of their port, the payer page to be on its own port with the ingress sent there and the protocol port reachable only from the switches and the back office, and no key or certificate in the rendered manifests. Ten mutations of the manifests are each caught.

Not covered: certificate rotation (the services reload certificates and the ring, but nothing here renews them), the in-cluster hops to Postgres, Kafka and Temporal (their own TLS), and the hop from the ingress to the pod.

## What this is not
- **Temporal is a single development node**, with no mTLS and no payload encryption; production uses a real cluster or Temporal Cloud.
- **Development only as it stands.** The overlay's secrets are well-known dev values. Production must supply `admin-users` (one hashed credential per person; made with `backoffice/cmd/mkuser`), `demo-pin`, `pg-password`, `db-url-backoffice` and one `db-url-N` per cell from a secret manager, and use managed or operator-run Postgres and Kafka behind the same environment variables. The in-cluster Postgres and Redpanda here are single-node stand-ins.
- **Authentication in front of the console is still one shared token**, which is not enough for anything shared. TLS is terminated by the ingress, and the hop from the ingress to the pod is plain HTTP, to the payer page's own port and the console (both inside a policy-isolated namespace).
- **Backups stay in the cluster** (see Backups below); there is no off-cluster copy.
- **No autoscaling.** The banks, router and back office run one replica (state in one process, ADR-017); a bank's ledger is in a file on its own volume. The switches run two (ADR-018), and so does the PSP, one leading and one ready to take over (ADR-109).
- **`psp-keys` must be your own.** The overlay's `auth` and `records` keys are published in this repository.
- **No Terraform.** Modules for AWS and Azure were not written because no Terraform was available here to validate them, and unvalidated infrastructure code is worse than none.
- **No disaster-recovery region.** Not built.
- **Not run on EKS or AKS.** Only on k3d.

## Runbook restarts from inside the cluster
Only the back office has a Kubernetes API token (`rbac.yaml`); its Role may `get` and `patch` the deployments the runbook catalogue lists as restartable, and nothing else. `make k8s-up` also writes the `backoffice-to-kube-api` egress policy from the cluster's own endpoint (the address cannot live in the manifests). Verified on a throwaway k3d cluster: with the router scaled to zero the monitor opened an incident, two people approved the restart runbook, the Deployment was patched and its generation moved, and the incident resolved once the router answered again.
