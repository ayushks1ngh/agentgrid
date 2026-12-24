# Backups and disaster recovery

How Agentgrid's production comes back after something goes wrong (ADR-100). **Nothing is hosted since 2026-12-25 (ADR-108); this is for whoever deploys it next.** The deployment it describes is one server in AWS Mumbai (ADR-095), with its database on Neon in Singapore and web traffic through a Cloudflare Tunnel.

## What can be lost, and how fast it comes back

| What fails | Recovery point (data lost) | Recovery time | How |
|---|---|---|---|
| A service or container (crash, restart, a deploy) | Nothing that was answered | Seconds | It restarts and reads its state back |
| The server's disk | What lives only on it: the sample banks' ledgers, the switch's audit file, settlement files and Kafka's topics. Orders, accounts and transactions are on Neon and are not lost | About 15 minutes | Recreate it and deploy (below). The sample banks start again from their opening balances, so they will disagree with older payments |
| A bad change to data (a wrong migration, a deleted row) | Up to Neon's history window | Minutes | A Neon branch from just before the change |
| Neon itself, or the project | Since the last backup (daily: up to 24 hours) | About 30 minutes | Restore the newest backup into a new database |
| The Mumbai region | As for the server's disk | About 30 minutes | Build the server in another region |

The switch's audit records are append-only and hash-chained, so a restore can be checked: the restore drill fails if any link is broken.

## Backups

- **Neon's point-in-time history.** Neon keeps history for the project's plan. This is the fastest way back from a bad change.
- **Our own backups, which don't depend on Neon.**
  - `make backup` runs `deploy/aws/backup.sh`. It takes a `pg_dump` of the database in `credentials/prod.env` and encrypts it with AES-256, using `credentials/backup.key`.
  - The newest 14 backups are kept in `credentials/backups/`.
  - With `BACKUP_BUCKET` set, each backup is also copied to S3.
- **The key.** It is made on the first run. Keep a second copy outside this machine, such as in a password manager. Without it, no backup can be read.
- **How often.** Daily. On this machine, for example, add a cron line:
  `30 2 * * * cd ~/npci && make backup >> credentials/backups/backup.log 2>&1`

### The S3 copy (optional)
1. Choose a globally unique name starting with `agentgrid-backups-`, and set `backup_bucket` in `deploy/aws/terraform/terraform.tfvars`.
2. Give the deploy user the `BackupBucketOnly` statement in `deploy/aws/iam-policy.json`, in the IAM console.
3. Run `make aws-up`. It creates a private, versioned, encrypted bucket that deletes backups after 35 days.
4. Set `BACKUP_BUCKET=<name>` in `credentials/.env`.

## The restore drill

Run `make restore-drill` at least monthly, and after any change to the schema.

The drill:
- checks the newest backup's checksum, then decrypts it;
- restores it into a throwaway Postgres container, and counts the rows in each service's tables;
- checks that the audit chain links;
- removes the container.

It never connects to production. Write the result and the date in the table at the end of this file.

## Runbooks

### The server is gone or broken
1. `make aws-up`: Terraform recreates the server. Check `ssh_allowed_cidrs` first, with `make aws-vars`.
2. `make deploy`: builds the images, copies them over, writes the settings and starts the stack. Cloudflare's tunnel reconnects by itself, using the token in `credentials/prod.env`.
3. Check `https://app.example.com/gw/v1/public/status`, and make a test payment.

### Undo a bad change to data (Neon branch)
1. In the Neon console, make a branch of `agentgrid-prod` from a time just before the change.
2. Check it with `psql`.
3. Either copy the rows you need back, or point production at the branch: replace `DATABASE_URL` in `credentials/prod.env` with the branch's pooled URL, then run `make deploy-env`.

### Neon is gone: restore a backup into a new database
1. Make a new Postgres database, on Neon or elsewhere.
2. Restore the newest backup into it:
   ```bash
   openssl enc -d -aes-256-cbc -pbkdf2 -iter 200000 -pass file:credentials/backup.key \
     -in credentials/backups/<newest>.dump.enc -out /tmp/db.dump
   docker run --rm -v /tmp/db.dump:/db.dump -e PGURL='<new database URL>' postgres:17-alpine \
     sh -c 'pg_restore --no-owner --no-privileges --exit-on-error -d "$PGURL" /db.dump'
   rm /tmp/db.dump
   ```
3. Put the new URL in `credentials/prod.env` as `DATABASE_URL`, then run `make deploy-env`.
4. Payments that were in flight when the backup was taken are reconciled by the usual sweeps. A lost reply is DEEMED, never failed.

### Mumbai is down: build in another region
1. Set `region` in `deploy/aws/terraform/terraform.tfvars` (for example `ap-southeast-1`) and add that region to the deploy user's IAM policy.
2. Run `make aws-up`, then `make deploy`. The database is not in Mumbai, so it needs no moving; what lives only on the old server's disk (above) is lost.
3. Run `make cloudflare-setup` if the tunnel needs routing again.

## Restore drills done

| Date | Backup | Tables | Restored in | Audit chain | By |
|---|---|---|---|---|---|
| 2026-11-17 | a seeded test database (not production) | 7 | 3 s | intact; a broken link and a corrupted file were both caught | Claude |
