MODULES := agent agentd core api switch backoffice bank psp tests/e2e adapters/anthropic adapters/openai adapters/kafka adapters/temporal platform/k8s
# credentials/.env (git-ignored) feeds optional settings such as Google sign-in into the stack.
COMPOSE := docker compose $(if $(wildcard credentials/.env),--env-file credentials/.env) -f platform/compose/docker-compose.yml

.PHONY: backup restore-drill cloudflare-setup aws-check aws-vars aws-plan aws-up aws-down aws-ssh deploy deploy-env sdk-pack-node sdk-pack-python sdk-pack-java browser-test smoke-gateway demo-traced demo-traced-down dev-keys demo-signed demo-signed-down demo-temporal demo-temporal-down test-temporal load-open load-failure images k8s-render k8s-check k8s-up k8s-down k8s-clean clean-go k8s-backup-now k8s-identity k8s-apiserver-policy load demo demo-down demo-cells demo-cells-down test race vet fmt lint generate breaking up down test-pg test-pg-e2e test-kafka smoke

test:
	@for m in $(MODULES); do (cd $$m && go test -count=1 ./...) || exit 1; done

# Includes the concurrency test in tests/e2e.
race:
	@for m in $(MODULES); do (cd $$m && go test -count=1 -race ./...) || exit 1; done

vet:
	@for m in $(MODULES); do (cd $$m && go vet ./...) || exit 1; done

fmt:
	@gofmt -l $(MODULES)

lint:
	cd api && buf lint

# Regenerate api/gen after changing a .proto. Needs protoc-gen-go and
# protoc-gen-connect-go on PATH (see CLAUDE.md).
generate:
	cd api && buf generate

# Run before changing api/. Needs api/ to exist on the main branch.
breaking:
	cd api && buf breaking --against '../.git#branch=main,subdir=api'

# Local network. Set SWITCH_PORT if 8080 is taken.
up:
	$(COMPOSE) up -d --build

down:
	$(COMPOSE) down -v --remove-orphans

# Runs the Postgres stores and the two-replica test against a real database in a throwaway container.
test-pg:
	@docker rm -f openupi-test-pg >/dev/null 2>&1; \
	docker run -d --rm --name openupi-test-pg -e POSTGRES_PASSWORD=test -e POSTGRES_DB=openupi -p 55432:5432 postgres:16-alpine >/dev/null && \
	for i in $$(seq 1 30); do docker exec openupi-test-pg pg_isready -U postgres >/dev/null 2>&1 && break; sleep 1; done; \
	sleep 1; \
	(cd switch && OPENUPI_TEST_PG=postgres://postgres:test@localhost:55432/openupi go test -count=1 ./pgstore/ && cd ../psp && OPENUPI_TEST_PG=postgres://postgres:test@localhost:55432/openupi go test -count=1 -race ./pgorders/ ./pgauth/ && cd ../backoffice && OPENUPI_TEST_PG=postgres://postgres:test@localhost:55432/openupi go test -count=1 -race ./pgstore/ && cd ../tests/e2e && OPENUPI_TEST_PG=postgres://postgres:test@localhost:55432/openupi go test -count=1 -race -run 'Replicas' ./...); rc=$$?; \
	docker stop openupi-test-pg >/dev/null; exit $$rc

# The same, plus the chaos suite on Postgres instead of memory.
test-pg-e2e:
	@docker rm -f openupi-test-pg >/dev/null 2>&1; \
	docker run -d --rm --name openupi-test-pg -e POSTGRES_PASSWORD=test -e POSTGRES_DB=openupi -p 55432:5432 postgres:16-alpine >/dev/null && \
	for i in $$(seq 1 30); do docker exec openupi-test-pg pg_isready -U postgres >/dev/null 2>&1 && break; sleep 1; done; \
	sleep 1; \
	(cd tests/e2e && OPENUPI_TEST_PG=postgres://postgres:test@localhost:55432/openupi go test -count=1 -race -run 'Chaos' ./...); rc=$$?; \
	docker stop openupi-test-pg >/dev/null; exit $$rc

# Runs the Kafka adapter against a real single-node broker in Docker. Redpanda
# speaks the Kafka protocol; the apache/kafka image crashes on some WSL2 kernels.
test-kafka:
	@docker rm -f openupi-test-kafka >/dev/null 2>&1; \
	docker run -d --rm --name openupi-test-kafka -p 19092:19092 redpandadata/redpanda:v24.2.7 \
	  redpanda start --overprovisioned --smp 1 --memory 512M --reserve-memory 0M --node-id 0 --check=false \
	  --kafka-addr PLAINTEXT://0.0.0.0:19092 --advertise-kafka-addr PLAINTEXT://localhost:19092 >/dev/null && \
	for i in $$(seq 1 60); do docker exec openupi-test-kafka rpk cluster info -X brokers=localhost:19092 >/dev/null 2>&1 && break; sleep 1; done; \
	(cd adapters/kafka && OPENUPI_TEST_KAFKA=localhost:19092 go test -count=1 -race -v ./... > /tmp/openupi-kafka-test.log 2>&1); rc=$$?; \
	grep -E "^(---|ok|FAIL|PASS)" /tmp/openupi-kafka-test.log; \
	docker stop openupi-test-kafka >/dev/null; exit $$rc

# Runs every merchant-gateway flow over HTTP against a throwaway stack and tears it down (docs/GATEWAY.md).
smoke-gateway:
	@sh platform/scripts/smoke-gateway.sh

# Brings up the whole stack (Postgres, broker, switch, banks, back office), makes
# one payment, checks it reached the console, then tears everything down.
smoke:
	@export SWITCH_PORT=18090 BACKOFFICE_PORT=18091 PSP_PORT=19000 ADMIN_TOKEN=smoke-token; \
	$(COMPOSE) up --build -d >/dev/null 2>&1 || { $(COMPOSE) down -v; exit 1; }; \
	until_ok() { n=$$1; shift; for i in $$(seq 1 $$n); do "$$@" >/dev/null 2>&1 && return 0; sleep 1; done; return 1; }; \
	overview() { curl -sf -H "Authorization: Bearer smoke-token" localhost:18091/api/overview | grep -q "$$1"; }; \
	pspseq() { curl -sf localhost:19000/api/payments | grep -q '"seq":[1-9]'; }; \
	paid() { (cd psp && go run ./cmd/pay -switch http://localhost:18090 -from alice@alpha -to bob@beta -amount 250 | grep -q TXN_STATE_SUCCESS); }; \
	rc=1; \
	if until_ok 90 curl -sf localhost:18090/healthz && until_ok 90 curl -sf localhost:19000/api/config && until_ok 60 paid; then \
	  until_ok 60 overview '"TXN_STATE_SUCCESS":1' && \
	  curl -sf -X POST localhost:19000/api/payments -d '{"from":"alice@alpha","to":"bob@beta","amount":"10","pin":"1234"}' | grep -q '"state":"SUCCESS"' && \
	  until_ok 60 pspseq && rc=0; \
	fi; \
	[ $$rc = 0 ] && echo "smoke: ok" || { echo "smoke: FAILED"; $(COMPOSE) logs --tail=30; }; \
	$(COMPOSE) down -v >/dev/null 2>&1; exit $$rc

# Starts the whole network and leaves it running, on ports that do not clash
# with the usual 8080 (often taken). Stop it with `make demo-down`.
DEMO_ENV := SWITCH_PORT=18090 BACKOFFICE_PORT=18091 PSP_PORT=19000
demo:
	@$(DEMO_ENV) $(COMPOSE) up --build -d || exit 1; \
	printf 'waiting for the apps'; \
	for i in $$(seq 1 60); do \
	  curl -sf localhost:19000/api/config >/dev/null && curl -s -o /dev/null localhost:18091/ && break; printf .; sleep 1; \
	done; echo; \
	curl -sf localhost:19000/api/config >/dev/null || { echo "psp did not come up; try: $(DEMO_ENV) $(COMPOSE) logs"; exit 1; }; \
	echo "Payer app:     http://localhost:19000   (PIN 1234)"; \
	echo "Admin console: http://localhost:18091   (token dev-admin-token, any user name)"; \
	echo "Stop with:     make demo-down"

demo-down:
	@$(DEMO_ENV) $(COMPOSE) down -v

# Mutual TLS and message signing (ADR-023). Makes development keys and certificates once
# (private keys are readable by the containers: development only), then runs the demo with
# every connection mutually authenticated, every call signed and every reply verified, and
# shows an unsigned call and a call without a client certificate being refused.
KEYS := platform/compose/keys
SIGNED_COMPOSE := $(DEMO_ENV) $(COMPOSE) -f platform/compose/signing.yml
SIGN_ENV := SIGN_PARTICIPANT=pay-cli SIGN_KEY_ID=pay-cli-1 SIGN_KEY_FILE=$(KEYS)/pay-cli-1.key SIGN_KEYRING=$(KEYS)/keyring.json
TLS_ENV := TLS_CERT_FILE=$(KEYS)/pay-cli.crt TLS_KEY_FILE=$(KEYS)/pay-cli.key TLS_CA_FILE=$(KEYS)/ca.crt
dev-keys:
	@test -f $(KEYS)/keyring.json || (cd core && go run ./sign/cmd/signkeys -dir ../$(KEYS) -dev-readable \
	  psp-alpha:psp switch-1:switch bank-a:bank bank-b:bank backoffice:backoffice pay-cli:psp loadgen:psp)
	@test -f $(KEYS)/ca.crt || (cd core && go run ./tlsx/cmd/tlscerts -dir ../$(KEYS)/tls -dev-readable \
	  switch=switch,localhost bank-a=bank-a bank-b=bank-b psp-alpha=psp-alpha,localhost backoffice=backoffice pay-cli=localhost loadgen=localhost \
	  && mv ../$(KEYS)/tls/* ../$(KEYS)/ && rmdir ../$(KEYS)/tls)

demo-signed: dev-keys
	@$(SIGNED_COMPOSE) up --build -d || exit 1; \
	printf 'waiting for the apps'; \
	for i in $$(seq 1 60); do curl -sf --cacert $(KEYS)/ca.crt https://localhost:19000/api/config >/dev/null && break; printf .; sleep 1; done; echo; \
	echo "--- payment over mutual TLS, signed (pay-cli holds a certificate and a key):"; \
	$(SIGN_ENV) $(TLS_ENV) go run ./psp/cmd/pay -switch https://localhost:18090 -from alice@alpha -to bob@beta -amount 10 2>&1 | tail -3; \
	echo "--- certificate but no signature (must be refused):"; \
	$(TLS_ENV) go run ./psp/cmd/pay -switch https://localhost:18090 -from alice@alpha -to bob@beta -amount 10 2>&1 | tail -2; \
	echo "--- no client certificate (must be refused):"; \
	curl -s -o /dev/null -w "HTTP %{http_code}\n" --cacert $(KEYS)/ca.crt -X POST -H 'content-type: application/proto' https://localhost:18090/openupi.v1.SwitchService/Pay; \
	echo "Payer app:     https://localhost:19000   (trust $(KEYS)/ca.crt; its calls are mutual TLS and signed too)"; \
	echo "Stop with:     make demo-signed-down"

demo-signed-down:
	@$(SIGNED_COMPOSE) down -v

# Runs the demo with tracing to Jaeger, makes one payment and shows its trace.
TRACED_COMPOSE := $(DEMO_ENV) $(COMPOSE) -f platform/compose/tracing.yml
demo-traced:
	@$(TRACED_COMPOSE) up --build -d || exit 1; \
	printf 'waiting for the apps'; \
	for i in $$(seq 1 60); do curl -sf http://localhost:19000/api/config >/dev/null && break; printf .; sleep 1; done; echo; \
	go run ./psp/cmd/pay -switch http://localhost:18090 -from alice@alpha -to bob@beta -amount 10 2>&1 | tail -3; \
	sleep 4; \
	echo "--- services that reported spans:"; curl -s http://localhost:16686/api/services; echo; \
	echo "Traces: http://localhost:16686   Stop with: make demo-traced-down"

demo-traced-down:
	@$(TRACED_COMPOSE) down -v

# Measures the payment path on this machine: 200 payers on bank A pay 200
# payees on bank B at rising concurrency, then checks the back office agrees.
# Runs in its own Compose project on its own ports, so it can run beside `make demo`.
LOAD_COMPOSE := SWITCH_PORT=28090 BACKOFFICE_PORT=28091 PSP_PORT=29000 docker compose -p openupi-load --env-file platform/compose/.load.env -f platform/compose/docker-compose.yml -f platform/compose/load.yml
LOAD_STEPS ?= 8,16,32,64
LOAD_DURATION ?= 20s
load:
	@cd psp && go run ./cmd/loadgen -gen 200 > ../platform/compose/.load.env
	@$(LOAD_COMPOSE) up --build -d >/dev/null 2>&1 || { $(LOAD_COMPOSE) down -v >/dev/null 2>&1; exit 1; }; \
	printf 'waiting for the network'; \
	for i in $$(seq 1 60); do curl -s -o /dev/null localhost:28091/ && curl -s -o /dev/null localhost:28090/healthz && break; printf .; sleep 1; done; echo; \
	sleep 3; \
	(cd psp && go run ./cmd/loadgen -switch http://localhost:28090 -accounts 200 -steps $(LOAD_STEPS) -duration $(LOAD_DURATION) \
	  -console http://localhost:28091 -token dev-admin-token); rc=$$?; \
	$(LOAD_COMPOSE) down -v >/dev/null 2>&1; exit $$rc

# Two cells behind a router: the base network plus a second switch with its own
# database, and a router the PSP talks to. Cell 1 on 18090, cell 2 on 18092,
# router on 18093, payer app on 19000, console on 18091.
CELLS_COMPOSE := $(DEMO_ENV) $(COMPOSE) -f platform/compose/cells.yml
demo-cells:
	@$(CELLS_COMPOSE) up --build -d || exit 1; \
	printf 'waiting for the apps'; \
	for i in $$(seq 1 60); do curl -sf localhost:19000/api/config >/dev/null && curl -sf localhost:18093/readyz >/dev/null && break; printf .; sleep 1; done; echo; \
	curl -sf localhost:18093/readyz >/dev/null || { echo "router not ready; try: $(CELLS_COMPOSE) logs"; exit 1; }; \
	echo "Payer app:     http://localhost:19000   (PIN 1234; payments spread over cells 1 and 2)"; \
	echo "Cell router:   http://localhost:18093/readyz"; \
	echo "Admin console: http://localhost:18091   (token dev-admin-token)"; \
	echo "Stop with:     make demo-cells-down"

demo-cells-down:
	@$(CELLS_COMPOSE) down -v

# Kubernetes (development overlay, two cells). Needs kubectl; k8s-up also needs a
# local k3d cluster (K3D_CLUSTER, default dev-cluster) and Docker. It deploys
# into its own namespace, `openupi`, and k8s-down deletes that namespace.
K3D_CLUSTER ?= dev-cluster
# Set K8S_CONTEXT to act on a specific kube context without switching the current one.
KUBECTL := kubectl $(if $(K8S_CONTEXT),--context $(K8S_CONTEXT))
K8S_DEV := platform/k8s/overlays/dev
# Development certificate for the ingress; never committed.
K8S_TLS := platform/k8s/.dev-tls
# Development identities for the services (mutual TLS certificates and signing keys); never committed.
K8S_ID := platform/k8s/.dev-identity
IMAGES := switch:switchd:switch cellrouter:cellrouterd:switch bank:bankd:bank psp:pspd:psp backoffice:backofficed:backoffice agentd:agentd:agentd

# image:cmd:module triples above; each becomes openupi/<image>:dev.
images:
	@for t in $(IMAGES); do \
	  img=$${t%%:*}; rest=$${t#*:}; cmd=$${rest%%:*}; mod=$${rest#*:}; \
	  docker build -q -f platform/Dockerfile --build-arg MODULE=$$mod --build-arg CMD=$$cmd -t openupi/$$img:dev . >/dev/null || exit 1; \
	  echo "built openupi/$$img:dev"; \
	done

k8s-render:
	@$(KUBECTL) kustomize --load-restrictor=LoadRestrictionsNone $(K8S_DEV)

k8s-check:
	@cd platform/k8s && go test -count=1 ./...

k8s-up: images
	@for t in $(IMAGES); do k3d image import -c $(K3D_CLUSTER) openupi/$${t%%:*}:dev >/dev/null || exit 1; done
	@# The namespace and the secrets come first: a pod that starts before its identity exists fails once and restarts.
	@$(KUBECTL) create namespace openupi --dry-run=client -o yaml | $(KUBECTL) apply -f - >/dev/null
	@test -f $(K8S_TLS)/entry.crt || (cd core && go run ./tlsx/cmd/tlscerts -dir ../$(K8S_TLS) -dev-readable entry=pay.openupi.example,console.openupi.example >/dev/null)
	@$(MAKE) --no-print-directory k8s-identity
	@$(KUBECTL) -n openupi create secret tls entry-tls --cert=$(K8S_TLS)/entry.crt --key=$(K8S_TLS)/entry.key --dry-run=client -o yaml | $(KUBECTL) apply -f - >/dev/null
	@$(KUBECTL) kustomize --load-restrictor=LoadRestrictionsNone $(K8S_DEV) | $(KUBECTL) apply -f -
	@$(MAKE) --no-print-directory k8s-apiserver-policy
	@echo "waiting for the workloads (the first start pulls images and builds volumes)"
	@$(KUBECTL) -n openupi rollout status statefulset/redpanda statefulset/postgres-1 statefulset/postgres-2 statefulset/postgres-backoffice statefulset/postgres-psp --timeout=300s
	@$(KUBECTL) -n openupi rollout status deploy/switch-1 deploy/switch-2 deploy/cellrouter deploy/bank-a deploy/bank-b deploy/psp-alpha deploy/backoffice deploy/agentd --timeout=300s
	@echo "Payer app:     kubectl -n openupi port-forward svc/psp-alpha 19000:9000   then http://localhost:19000"
	@echo "Admin console: kubectl -n openupi port-forward svc/backoffice 18091:8090  then http://localhost:18091 (tokens dev-alice-token or dev-bob-token; the name comes from the token)"
	@echo "Through the ingress (TLS, development certificate in $(K8S_TLS)): curl --cacert $(K8S_TLS)/ca.crt --resolve pay.openupi.example:443:<ingress address> https://pay.openupi.example/"
	@echo "Back up now:   make k8s-backup-now   (a CronJob also runs every six hours)"
	@echo "Stop with:     make k8s-down"

# Makes (once) a development CA, a certificate for each service and an Ed25519 signing key for
# each participant, and puts them in the cluster as Secrets: identity-<service> (certificate,
# key, CA, signing key) and sign-keyring (the public keys and who may call what). Development
# only: production gets these from its PKI and KMS (ADR-023), supplied the same way.
K8S_PARTICIPANTS := psp-alpha:psp switch-1:switch switch-2:switch bank-a:bank bank-b:bank backoffice:backoffice
k8s-identity:
	@test -f $(K8S_ID)/keyring.json || (cd core && go run ./sign/cmd/signkeys -dir ../$(K8S_ID) -dev-readable $(K8S_PARTICIPANTS) >/dev/null)
	@test -f $(K8S_ID)/ca.crt || (cd core && go run ./tlsx/cmd/tlscerts -dir ../$(K8S_ID)/tls -dev-readable \
	  psp-alpha=psp-alpha switch-1=switch-1 switch-2=switch-2 bank-a=bank-a bank-b=bank-b backoffice=backoffice cellrouter=cellrouter >/dev/null \
	  && mv ../$(K8S_ID)/tls/* ../$(K8S_ID)/ && rmdir ../$(K8S_ID)/tls)
	@for s in psp-alpha switch-1 switch-2 bank-a bank-b backoffice; do \
	  $(KUBECTL) -n openupi create secret generic identity-$$s --from-file=ca.crt=$(K8S_ID)/ca.crt --from-file=tls.crt=$(K8S_ID)/$$s.crt \
	    --from-file=tls.key=$(K8S_ID)/$$s.key --from-file=sign.key=$(K8S_ID)/$$s-1.key --dry-run=client -o yaml | $(KUBECTL) apply -f - >/dev/null || exit 1; \
	done
	@$(KUBECTL) -n openupi create secret generic identity-cellrouter --from-file=ca.crt=$(K8S_ID)/ca.crt --from-file=tls.crt=$(K8S_ID)/cellrouter.crt \
	  --from-file=tls.key=$(K8S_ID)/cellrouter.key --dry-run=client -o yaml | $(KUBECTL) apply -f - >/dev/null
	@$(KUBECTL) -n openupi create secret generic sign-keyring --from-file=keyring.json=$(K8S_ID)/keyring.json --dry-run=client -o yaml | $(KUBECTL) apply -f - >/dev/null
	@echo "service identities in place (development CA and keys in $(K8S_ID))"

# The back office restarts workloads through the Kubernetes API, so its egress policy must
# allow the API server's own address, which is cluster-specific and so is read from the
# cluster at deploy time instead of being written into the manifests (a test forbids any
# address range in them). Only the back office, only that address and port.
k8s-apiserver-policy:
	@ips=$$($(KUBECTL) get endpoints kubernetes -o jsonpath='{.subsets[0].addresses[*].ip}'); port=$$($(KUBECTL) get endpoints kubernetes -o jsonpath='{.subsets[0].ports[0].port}'); \
	test -n "$$ips" -a -n "$$port" || { echo "cannot find the API server's address"; exit 1; }; \
	{ echo "apiVersion: networking.k8s.io/v1"; echo "kind: NetworkPolicy"; echo "metadata: { name: backoffice-to-kube-api, namespace: openupi }"; \
	  echo "spec:"; echo "  podSelector: { matchLabels: { openupi/role: backoffice } }"; echo "  policyTypes: [Egress]"; echo "  egress:"; echo "    - to:"; \
	  for ip in $$ips; do echo "        - ipBlock: { cidr: $$ip/32 }"; done; echo "      ports: [{ port: $$port }]"; } | $(KUBECTL) apply -f - >/dev/null; \
	echo "back office may reach the API server at $$ips:$$port"

# Runs every database's backup once, now, and waits: each one dumps, restores into
# a scratch database and compares before it keeps the file.
k8s-backup-now:
	@for b in backup-1 backup-2 backup-backoffice backup-psp; do $(KUBECTL) -n openupi delete job $$b-now --ignore-not-found >/dev/null; $(KUBECTL) -n openupi create job $$b-now --from=cronjob/$$b >/dev/null || exit 1; done
	@for b in backup-1 backup-2 backup-backoffice backup-psp; do $(KUBECTL) -n openupi wait --for=condition=complete job/$$b-now --timeout=180s >/dev/null || { $(KUBECTL) -n openupi logs job/$$b-now; exit 1; }; $(KUBECTL) -n openupi logs job/$$b-now | tail -1; done

k8s-down:
	@$(KUBECTL) delete validatingadmissionpolicybinding,validatingadmissionpolicy openupi-restart-annotations-only --ignore-not-found >/dev/null 2>&1 || true
	@$(KUBECTL) delete namespace openupi --ignore-not-found --wait=true

# Give the disk back after a Kubernetes run: the namespace, the images built for it
# and the development identities. The k3d cluster itself is left alone; delete it with
# `k3d cluster delete <name>` if you made it for this.
k8s-clean: k8s-down
	@for t in $(IMAGES); do docker image rm -f openupi/$${t%%:*}:dev >/dev/null 2>&1 || true; done
	@rm -rf $(K8S_TLS) $(K8S_ID)
	@echo "removed the openupi namespace, its images and the development identities"

# The Go build and test caches grow by a gigabyte or more over a few test runs.
clean-go:
	@go clean -cache -testcache

# Open loop: arrivals at fixed rates whatever the switch does, timed from when
# each was due. Finds the rate the system keeps up with and what happens past it.
LOAD_RATES ?= 100,200,300,400,500,600
load-open:
	@cd psp && go run ./cmd/loadgen -gen 200 > ../platform/compose/.load.env
	@$(LOAD_COMPOSE) up --build -d >/dev/null 2>&1 || { $(LOAD_COMPOSE) down -v >/dev/null 2>&1; exit 1; }; \
	printf 'waiting for the network'; \
	for i in $$(seq 1 60); do curl -s -o /dev/null localhost:28091/ && curl -s -o /dev/null localhost:28090/healthz && break; printf .; sleep 1; done; echo; \
	sleep 3; \
	(cd psp && go run ./cmd/loadgen -switch http://localhost:28090 -accounts 200 -rates $(LOAD_RATES) -duration $(LOAD_DURATION) \
	  -console http://localhost:28091 -token dev-admin-token -wait 300s); rc=$$?; \
	echo "the switch's own database (the source of truth), by state:"; \
	$(LOAD_COMPOSE) exec -T postgres psql -U postgres -d openupi -tAc "select case state when 6 then 'SUCCESS' when 7 then 'DECLINED' when 8 then 'FAILED' when 9 then 'DEEMED' when 12 then 'REVERSED' else 'IN FLIGHT ('||state||')' end, count(*) from txn group by state order by state" 2>/dev/null | sed 's/^/  /'; \
	$(LOAD_COMPOSE) down -v >/dev/null 2>&1; exit $$rc

# Failure under load: hold an arrival rate, stop a service for a while, start it
# again, then check that everything the switch accepted resolved and nothing was
# lost or doubled. Change the fault with LOAD_FAIL_SERVICE (bank-b, bank-a,
# switch, backoffice, redpanda, postgres).
LOAD_FAIL_SERVICE ?= bank-b
# stop = kill and restart the service (a crash: anything it kept only in memory is gone;
# the sample banks keep their ledgers in memory). pause = freeze it and thaw it
# (an outage: nothing is lost). Compare the two for the banks.
LOAD_FAIL_MODE ?= stop
LOAD_FAIL_RATE ?= 200
LOAD_FAIL_AFTER ?= 12
LOAD_FAIL_FOR ?= 12
LOAD_FAIL_DURATION ?= 45s
load-failure:
	@cd psp && go run ./cmd/loadgen -gen 200 > ../platform/compose/.load.env
	@$(LOAD_COMPOSE) up --build -d >/dev/null 2>&1 || { $(LOAD_COMPOSE) down -v >/dev/null 2>&1; exit 1; }; \
	printf 'waiting for the network'; \
	for i in $$(seq 1 60); do curl -s -o /dev/null localhost:28091/ && curl -s -o /dev/null localhost:28090/healthz && break; printf .; sleep 1; done; echo; \
	sleep 3; \
	(cd psp && go run ./cmd/loadgen -switch http://localhost:28090 -accounts 200 -rates $(LOAD_FAIL_RATE) -duration $(LOAD_FAIL_DURATION) -tolerant \
	  -console http://localhost:28091 -token dev-admin-token -wait 300s > ../platform/compose/.load.out 2>&1) & lg=$$!; \
	sleep $(LOAD_FAIL_AFTER); echo "$(LOAD_FAIL_MODE) $(LOAD_FAIL_SERVICE) for $(LOAD_FAIL_FOR)s"; $(LOAD_COMPOSE) $(LOAD_FAIL_MODE) $(LOAD_FAIL_SERVICE) >/dev/null 2>&1; \
	sleep $(LOAD_FAIL_FOR); echo "restoring $(LOAD_FAIL_SERVICE)"; $(LOAD_COMPOSE) $(if $(filter pause,$(LOAD_FAIL_MODE)),unpause,start) $(LOAD_FAIL_SERVICE) >/dev/null 2>&1; \
	wait $$lg; rc=$$?; cat platform/compose/.load.out; \
	echo "the switch's own database (the source of truth), by state:"; \
	$(LOAD_COMPOSE) exec -T postgres psql -U postgres -d openupi -tAc "select case state when 6 then 'SUCCESS' when 7 then 'DECLINED' when 8 then 'FAILED' when 9 then 'DEEMED' when 12 then 'REVERSED' else 'IN FLIGHT ('||state||')' end, count(*) from txn group by state order by state" 2>/dev/null | sed 's/^/  /'; \
	$(LOAD_COMPOSE) down -v >/dev/null 2>&1; exit $$rc

# Runs the Temporal adapter against a real Temporal dev server in Docker: the
# engine contract suite the in-process engine also passes. The image is pinned
# (server 1.32.0) to match the pinned Go SDK (ADR-020).
TEMPORAL_IMAGE := temporalio/temporal:1.9.1
test-temporal:
	@docker rm -f openupi-test-temporal >/dev/null 2>&1; \
	docker run -d --rm --name openupi-test-temporal -p 57233:7233 $(TEMPORAL_IMAGE) server start-dev --ip 0.0.0.0 --headless >/dev/null && \
	(cd adapters/temporal && OPENUPI_TEST_TEMPORAL=localhost:57233 go test -count=1 -timeout 280s ./... 2>&1 | grep -v "^go: downloading"; exit $${PIPESTATUS:-0}) ; rc=$$?; \
	docker stop openupi-test-temporal >/dev/null 2>&1; exit $$rc

# The demo with long-running work in Temporal instead of in the processes
# (ADR-020). Temporal UI: http://localhost:18233.
TEMPORAL_COMPOSE := $(DEMO_ENV) WORKFLOW_ENGINE=temporal $(COMPOSE) --profile temporal
demo-temporal:
	@$(TEMPORAL_COMPOSE) up --build -d || exit 1; \
	printf 'waiting for the apps'; \
	for i in $$(seq 1 90); do curl -sf localhost:19000/api/config >/dev/null && curl -s -o /dev/null localhost:18091/ && curl -s -o /dev/null localhost:18233/ && break; printf .; sleep 1; done; echo; \
	echo "Payer app:      http://localhost:19000   (PIN 1234)"; \
	echo "Admin console:  http://localhost:18091   (token dev-admin-token)"; \
	echo "Temporal UI:    http://localhost:18233   (workflows, schedules)"; \
	echo "Stop with:      make demo-temporal-down"

demo-temporal-down:
	@$(TEMPORAL_COMPOSE) down -v

# The server SDKs against the shared conformance cases (sdk/conformance/vectors.json, ADR-061).
sdk-test:
	cd sdk/node && node --test test/*.test.js
	cd sdk && python3 -m unittest discover -s python
	cd sdk/go && go test ./...
	php sdk/php/tests/conformance.php
	php sdk/php/tests/agent.php
	@out=$$(mktemp -d) && javac --release 11 -d $$out sdk/java/src/site/agentgrid/sdk/*.java sdk/java/test/Conformance.java sdk/java/test/AgentConformance.java && java -cp $$out Conformance sdk/conformance/vectors.json && java -cp $$out AgentConformance sdk/conformance/vectors.json; rc=$$?; rm -rf $$out; exit $$rc

# Every page in Chromium at 360 px and desktop width, light and dark, against an in-memory pspd
# (ADR-082). First time: cd tests/browser && npm ci && npx playwright install chromium
browser-test:
	cd tests/browser && npx playwright test

# Release dry runs (P4.2b): each builds and checks a package locally and uploads nothing.
# PACK_DIR holds the outputs and, for Python, a throwaway venv with build and twine.
PACK_DIR ?= $(shell mktemp -d)
SDK_VERSION := 0.1.0

sdk-pack-node:
	cd sdk/node && npm pack --dry-run

sdk-pack-python:
	@test -x $(PACK_DIR)/venv/bin/twine || (python3 -m venv $(PACK_DIR)/venv && $(PACK_DIR)/venv/bin/pip install -q build twine)
	@rm -rf $(PACK_DIR)/python-src && cp -r sdk/python $(PACK_DIR)/python-src && rm -rf $(PACK_DIR)/python-src/__pycache__ # build from a copy: setuptools leaves egg-info beside the source
	$(PACK_DIR)/venv/bin/python -m build --outdir $(PACK_DIR)/python $(PACK_DIR)/python-src
	$(PACK_DIR)/venv/bin/twine check --strict $(PACK_DIR)/python/*
	@ls -l $(PACK_DIR)/python

# Maven Central's upload bundle: site/agentgrid/openupi-gateway/<version>/ with the jar, sources,
# javadoc and pom, each with .md5 and .sha1. GPG signatures (.asc) go beside each file once a
# signing key exists; Central refuses a bundle without them.
sdk-pack-java:
	@set -e; out=$(PACK_DIR)/java; v=$(SDK_VERSION); a=openupi-gateway; \
	repo=$$out/bundle/site/agentgrid/$$a/$$v; rm -rf $$out; mkdir -p $$out/classes $$out/doc $$repo; \
	javac --release 11 -d $$out/classes sdk/java/src/site/agentgrid/sdk/*.java; \
	jar --create --file $$repo/$$a-$$v.jar -C $$out/classes .; \
	jar --create --file $$repo/$$a-$$v-sources.jar -C sdk/java/src .; \
	javadoc -quiet -Xdoclint:none --release 11 -d $$out/doc -sourcepath sdk/java/src in.openupi >/dev/null; \
	jar --create --file $$repo/$$a-$$v-javadoc.jar -C $$out/doc .; \
	cp sdk/java/pom.xml $$repo/$$a-$$v.pom; \
	for f in $$repo/*; do md5sum $$f | cut -d' ' -f1 > $$f.md5; sha1sum $$f | cut -d' ' -f1 > $$f.sha1; done; \
	(cd $$out/bundle && zip -qr ../central-bundle.zip .); \
	unzip -l $$out/central-bundle.zip


# ---- AWS (ADR-095): one small ARM server, Cloudflare Tunnel, Neon. See deploy/aws/README.md.
# AWS keys, the alert email and the production secrets come from credentials/.env (git-ignored).
AWS_ENV := set -a; . ./credentials/.env; set +a; export AWS_DEFAULT_REGION=$${AWS_DEFAULT_REGION:-ap-south-1}; export PATH=$$HOME/.local/bin:$$PATH;
TFDIR := deploy/aws/terraform

aws-check:
	@$(AWS_ENV) aws sts get-caller-identity --query '[Account,Arn]' --output text

aws-vars:
	@$(AWS_ENV) test -n "$$AWS_ALERT_EMAIL" || { echo "set AWS_ALERT_EMAIL in credentials/.env"; exit 1; }; \
	ip=$$(curl -fsS https://checkip.amazonaws.com); \
	printf 'ssh_allowed_cidrs = ["%s/32"]\nalert_email = "%s"\n' "$$ip" "$$AWS_ALERT_EMAIL" > $(TFDIR)/terraform.tfvars; \
	echo "SSH allowed from $$ip"

aws-plan: aws-vars
	@$(AWS_ENV) terraform -chdir=$(TFDIR) init -input=false >/dev/null && terraform -chdir=$(TFDIR) plan -input=false

aws-up: aws-vars
	@$(AWS_ENV) terraform -chdir=$(TFDIR) init -input=false >/dev/null && terraform -chdir=$(TFDIR) apply -input=false

aws-down:
	@$(AWS_ENV) terraform -chdir=$(TFDIR) destroy -input=false

aws-ssh:
	@$(AWS_ENV) ssh -i credentials/aws/agentgrid-deploy ubuntu@$$(terraform -chdir=$(TFDIR) output -raw server_ip)

deploy:
	@$(AWS_ENV) deploy/aws/deploy.sh

deploy-env:
	@$(AWS_ENV) deploy/aws/deploy.sh --env-only

# Database backups (ADR-100): an encrypted pg_dump of the production database into
# credentials/backups/ (and S3 when BACKUP_BUCKET is set), and a restore drill that proves the
# newest one restores, in a throwaway container. See docs/RUNBOOK_DR.md.
backup:
	@$(AWS_ENV) deploy/aws/backup.sh

restore-drill:
	@deploy/aws/restore-drill.sh

cloudflare-setup:
	@deploy/aws/cloudflare.sh
