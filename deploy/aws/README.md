# Agentgrid on AWS

> A worked example, not a running service: the owner's own deployment was shut down on 2026-12-25 (ADR-108). Put your domain in place of `example.com` here, in `prod.env`, and as `AG_DOMAIN` in `credentials/.env`.

One small ARM server in Mumbai runs the whole stack with Docker Compose. Cloudflare carries the web traffic and Neon holds the database. There is no load balancer, NAT gateway or managed database to pay for (ADR-095).

| Address | Serves | Through |
|---|---|---|
| `example.com` | Landing page | Vercel |
| `app.example.com` | Sign-in, console, payer app, checkout, agent API and MCP | Tunnel → `psp-alpha:9000` |
| `ops.example.com` | Operator console, only for `OPS_EMAILS` | Tunnel + Cloudflare Access → `backoffice:8090` |
| `wa.example.com` | Twilio's WhatsApp webhook | Tunnel → `psp-alpha:9100` |

## What it costs
- `t4g.small` (2 ARM CPUs, 2 GB), 20 GB gp3 and a public IPv4 address: roughly $15–18 a month in `ap-south-1`. This is an estimate; check the EC2 pricing page.
- Budget alerts email you at 50% and 100% of $20, and when the month's forecast passes $20 (`budget_monthly_usd`).
- The IAM policy (`iam-policy.json`) limits the deploy user to EC2 in Mumbai, to `t4g` servers up to medium, to no NAT, transit or VPN gateways, and to budgets.

## One-time setup (the owner)
1. **IAM user.**
   - In IAM, create the user `agentgrid-deploy` with no console access.
   - Attach `iam-policy.json` as an inline policy.
   - Create an access key and put it in `credentials/.env` as `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY`.
   - Also set `AWS_ALERT_EMAIL` (where budget alerts go) and `OPS_EMAILS` (who may open the console).
2. **Cloudflare.**
   - Create an API token with Zone · DNS · Edit (example.com), Account · Cloudflare Tunnel · Edit, and Account · Access: Apps and Policies · Edit.
   - Save it as `CLOUDFLARE_API_TOKEN` in `credentials/.env`.
3. **Neon.**
   - Create a project in the Asian region nearest India.
   - Put its connection string in `credentials/prod.env` as `DATABASE_URL`. The local demo keeps the one in `credentials/.env`.
4. **Google.**
   - Add `https://app.example.com/auth/google/callback` to the OAuth client's redirect URIs.
5. **Brevo.**
   - Allow the server's IP address (`make aws-up` prints it).

## Commands
```sh
make aws-check         # who the keys are
make aws-plan          # what Terraform would create
make aws-up            # create the server, firewall and budget
make cloudflare-setup  # tunnel, DNS, the ops login; saves the tunnel token
make deploy            # build for ARM, ship, start (or update)
make deploy-env        # settings or secrets changed: refresh and restart
make aws-ssh           # a shell on the server
make aws-down          # delete everything Terraform made
```

## What lives where
- **`terraform/`.** The server, its firewall (SSH from your IP only) and the budget. The state file is `credentials/aws/terraform.tfstate`, kept out of git. Sizes and the region are variables in `variables.tf`.
- **`prod.env`.** Non-secret production settings: addresses, the passkey domain, the cookie mode.
- **`credentials/.env` and `credentials/prod.env`.** The secrets. `deploy.sh` joins the settings and secrets into the server's `/opt/agentgrid/agentgrid.env` (mode 600).
- **`platform/compose/docker-compose.prod.yml`.** The override on top of the usual compose file: images instead of builds, restart policies, log limits and the `cloudflared` service.
- **`deploy.sh`.** Cross-compiles each Go service for `linux/arm64` (`platform/Dockerfile` uses `$BUILDPLATFORM`), copies the images over SSH, and restarts what changed. Nothing is built on the server and there is no registry.

Moving to a bigger server, another region or another provider means changing settings (`variables.tf`, `prod.env`), not code.
