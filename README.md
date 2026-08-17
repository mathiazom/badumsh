# 💾 badumsh

_**Ba**ckup Docker **d**atabase d**um**p over S**SH**!_

Backs up `pg_dumpall` dumps over SSH, keeps the last N per container, and lets
you browse/diff them from a simple TUI. Single Go binary, no dependencies.

## Build

```bash
go build -o badumsh badumsh.go
```

## Configure

```bash
./badumsh -init      # writes config.yml - edit it, then you're set
```

## Run

```bash
./badumsh -backup           # run a backup for every container + retention cleanup
./badumsh                   # interactive menu (browse dumps/diffs, backup, cleanup)
./badumsh -summary          # non-interactive latest-vs-previous report
./badumsh -cleanup [-yes]   # preview (or apply) retention cleanup
```

## Docker

```bash
docker build -t badumsh .

docker run -d --restart unless-stopped \
  -e CRON_SCHEDULE="*/15 * * * *" \
  -v $(pwd)/config.yml:/config/config.yml:ro \
  -v $(pwd)/backups:/backups \
  -v ~/.ssh/id_ed25519:/ssh-keys/id_ed25519:ro \
  -v ~/.ssh/known_hosts:/ssh-keys/known_hosts:ro \
  badumsh
```

### Docker Compose

Pushes to `main` auto-build Docker image and publish to GitHub packages.

```bash
cp docker-compose.example.yml docker-compose.yml
docker compose up -d
```

