[![Contributors][contributors-shield]][contributors-url]
[![Forks][forks-shield]][forks-url]
[![Stargazers][stars-shield]][stars-url]
[![Issues][issues-shield]][issues-url]
[![License][license-shield]][license-url]

# monomail-sync

A self-contained web interface for [imapsync](https://imapsync.lamiral.info/) built for IT administrators to migrate single or bulk mailboxes across IMAP servers with domain profiles, live Server-Sent Events (SSE) progress tracking, and step-by-step error diagnostics.

## Screenshots

### Migration Workspace & Active Domain Banner
![Migration Workspace](docs/screenshots/workspace.png)

### Domain Profiles & Server Reachability Check
![Domains](docs/screenshots/domains.png)

### Bulk Import Preview & Live SSE Progress
![Bulk Progress](docs/screenshots/bulk-progress.png)

### 6-Step Task Timeline & Actionable Error Guidance
![Task Steps](docs/screenshots/task-steps.png)

### Task Log & Diagnostics Modal
![Task Log Modal](docs/screenshots/task-log-modal.png)

### System Health, Active Sessions & Audit Log
![Admin Panel](docs/screenshots/admin.png)

### Responsive Mobile View
![Mobile Workspace](docs/screenshots/mobile.png)

## Quick Start

### Prerequisites

- Go 1.26+ (CGO enabled for SQLite)
- [imapsync](https://imapsync.lamiral.info/) installed and available in `$PATH`

### Run Locally

```bash
export MONOMAIL_SYNC_ENCRYPTION_KEY="$(openssl rand -base64 32)"
go run . -config ./config/config.sample.yml
```

Open `http://localhost:8000`. Default credentials (`admin` / `admin`) should be changed immediately in `/admin` or via configuration.

### Systemd (Production)

Templates, static assets, and favicon are embedded directly in the binary via `go:embed`.

```bash
go build -o /usr/local/bin/monomail-sync .

sudo useradd -r -s /usr/sbin/nologin -d /var/lib/monomail-sync monomail-sync
sudo install -d -m 0750 -o monomail-sync -g monomail-sync /var/lib/monomail-sync/{LOG_imapsync,logs}
sudo install -m 0640 -o root -g monomail-sync config/config.sample.yml /etc/monomail-sync.yml

sudo sh -c 'umask 077; printf "MONOMAIL_SYNC_ENCRYPTION_KEY=%s\n" "$(openssl rand -base64 32)" > /etc/monomail-sync.env'
```

```bash
sudo cp deploy/systemd/monomail-sync.service /etc/systemd/system/monomail-sync.service
sudo systemctl daemon-reload
sudo systemctl enable --now monomail-sync
```

### Docker Compose

Ready-to-use manifests are included under `deploy/docker/`:

```bash
export MONOMAIL_SYNC_ENCRYPTION_KEY="$(openssl rand -base64 32)"
export MONOMAIL_SYNC_ADMIN_PASS="change-this-strong-password"
docker compose -f deploy/docker/docker-compose.yml up -d --build
```

To also start the bundled headless DavMail gateway for Exchange EWS migrations:

```bash
cp deploy/davmail/davmail.properties.example deploy/davmail/davmail.properties
# Edit davmail.url in deploy/davmail/davmail.properties to point to your Exchange EWS URL.
docker compose -f deploy/docker/docker-compose.yml --profile ews up -d --build
```

## Exchange EWS Migration (Native & DavMail)

Hosted Exchange environments often disable IMAP4 while keeping Exchange Web Services (EWS) enabled.

### Native Parallel EWS Engine (Recommended)

Select **Exchange (EWS)** (`tls_mode=ews`, port `443`) as the source server in `/domains` and enter your Exchange hostname (e.g. `mail.example.com` or `https://mail.example.com/ews/exchange.asmx`). `monomail-sync` fetches Exchange folders via paginated `FindItem`, downloads MIME payloads in byte-capped `GetItem` batches across 6 parallel workers per mailbox, deduplicates by `Message-ID` on the target IMAP server, and streams live progress over SSE with no Java/DavMail dependency.

### Legacy DavMail Bridge (Optional)

If you prefer bridging EWS to local IMAP with [DavMail](https://davmail.sourceforge.net/) in headless server mode:

1. Run DavMail bound strictly to loopback (`127.0.0.1:1143`) using either `docker compose --profile ews` above or systemd:

```bash
sudo useradd -r -s /usr/sbin/nologin -d /opt/davmail davmail
# Unpack official DavMail archive into /opt/davmail (requires Java 17+ at /usr/bin/java)
sudo install -d -m 0750 -o root -g davmail /etc/davmail
sudo install -m 0640 -o root -g davmail deploy/davmail/davmail.properties.example /etc/davmail/davmail.properties
sudo cp deploy/systemd/davmail.service /etc/systemd/system/davmail.service
sudo systemctl daemon-reload && sudo systemctl enable --now davmail
```

2. Verify `davmail.imapAutoExpunge=false` is set so source messages are never auto-expunged during migration.
3. Keep `server.maxConcurrentSyncs` at `2` or `3` to stay within Exchange EWS throttling limits.
4. In `/domains`, select the **Exchange (DavMail EWS)** preset (`127.0.0.1:1143`, Plain, loopback only) as the source server and configure your target IMAP server (e.g. Zimbra over TLS on port `993`).
5. Run single or bulk migrations from `/` as usual; DavMail maps localized Exchange folder names automatically to standard IMAP `SPECIAL-USE` folders (`INBOX`, `Sent`, `Drafts`, `Trash`, `Junk`).

> Note: IMAP migrates email folders only. For calendars and contacts, DavMail also exposes local CalDAV/CardDAV on `127.0.0.1:1080` (or export `.ics`/`.vcf` via EWS and import into the target server).

## Features

### Domain-First Workflow (`/domains`)
- Define source and destination IMAP server profiles per domain (host, port, TLS/STARTTLS/Plain mode, optional self-signed certificate override, default account suffix)
- Provider presets (Custom, Gmail, Google Workspace, Outlook, Exchange (EWS), Exchange (DavMail EWS), Yahoo, Yandex, Zoho Mail, iCloud, GMX, ProtonMail)
- One-click source and destination server reachability test
- Active Domain Banner visible on every page showing the active domain, transfer direction, and TLS mode

### Single & Bulk Migration (`/`)
- Single account credential validation, folder-by-folder mailbox comparison, and sync launch
- Bulk import via pasted list or CSV/TXT upload with preview validation and automatic domain suffix completion
- Parallel pre-flight credential testing before starting a bulk job
- Queue multi-select actions: bulk retry, cancel, validate, and delete
- Live SSE updates with a 6-step progress timeline, folder/message counters, transfer speed, and actionable error hints

### System & Security (`/admin`)
- Strict TLS 1.2+ certificate verification enabled by default
- AES-256-GCM credential encryption at rest (`MONOMAIL_SYNC_ENCRYPTION_KEY`)
- Passwords passed to `imapsync` through `0600` temporary passfiles (`--passfile1` / `--passfile2`), never via CLI arguments
- Opaque SHA-256 session cookies (`HttpOnly`, `SameSite=Lax`), double-submit CSRF protection, login rate limiting (`429`), and strict CSP with zero inline scripts or styles
- Admin password management, active session viewer/revocation, audit log, and system health diagnostics
- Turkish and English UI (`TR` / `EN`) with light and dark themes

## Configuration

Default config path: `/etc/monomail-sync.yml` (override with `-config /path/to/config.yml`).

```yaml
language: en        # en | tr
port: 8000
trustedProxies: []

databaseInfo:
  adminName: admin
  adminPass: admin
  databasePath: ./db.db

sourceAndDestination:
  SourceServer: "imap.example.com"
  SourceMail: "@example.com"
  DestinationServer: "imap.example.com"
  DestinationMail: "@example.com"

email:
  SMTPHost: ""
  SMTPPort: "587"
  SMTPFrom: ""
  SMTPUser: ""
  SMTPPassword: ""

rateLimit:
  loginMaxPerIP: 20
  loginMaxPerAccount: 10
  windowMinutes: 5

server:
  readTimeoutSeconds: 30
  writeTimeoutSeconds: 60
  idleTimeoutSeconds: 120
  maxConcurrentSyncs: 5
```

All core settings can also be overridden with `MONOMAIL_SYNC_*` environment variables (`MONOMAIL_SYNC_LANGUAGE`, `MONOMAIL_SYNC_PORT`, `MONOMAIL_SYNC_ADMIN_NAME`, `MONOMAIL_SYNC_ADMIN_PASS`, `MONOMAIL_SYNC_DB_PATH`, `MONOMAIL_SYNC_TRUSTED_PROXIES`, `MONOMAIL_SYNC_MAX_CONCURRENT_SYNCS`, `MONOMAIL_SYNC_SMTP_*`).

## API Endpoints

| Method | Path | Description |
|--------|------|-------------|
| `GET` | `/health` | Health check (no auth) |
| `GET` | `/login` | Login page |
| `POST` | `/auth/login` | Authenticate session |
| `POST` | `/auth/logout` | End current session |
| `POST` | `/auth/password` | Change administrator password |
| `GET` | `/` | Migration workspace |
| `GET` | `/domains` | Domain profiles page |
| `GET` | `/admin` | System & security panel |
| `GET` | `/api/events` | Real-time SSE progress stream |
| `GET/POST/PUT/DELETE` | `/api/domains`, `/api/domains/:id` | Domain profile CRUD |
| `POST` | `/api/domains/:id/activate` | Set active domain |
| `POST` | `/api/domains/:id/test` | Test source/destination reachability |
| `POST` | `/api/validate/step`, `/api/validate/stats` | Credential validation & folder comparison |
| `GET/POST/DELETE` | `/api/tasks`, `/api/tasks/:id` | List, create, delete sync tasks |
| `POST` | `/api/tasks/:id/cancel`, `/api/tasks/:id/retry` | Cancel or retry a task |
| `POST` | `/api/tasks/bulk` | Bulk queue actions |
| `GET` | `/api/tasks/:id/log`, `/api/task/progress` | Task log and progress |
| `POST` | `/api/bulk/preview`, `/api/bulk/validate`, `/api/bulk` | Bulk import preview, pre-test, and launch |
| `GET` | `/api/bulk/jobs`, `/api/bulk/status` | Bulk job history and status |
| `GET` | `/api/i18n` | Active language dictionary |
| `POST` | `/api/language` | Switch UI language (`en` / `tr`) |
| `GET/PUT` | `/api/settings` | Legacy server settings compatibility |
| `GET` | `/api/stats`, `/api/system`, `/api/audit`, `/api/sessions` | Dashboard metrics, health, audit, sessions |
| `POST` | `/api/sessions/:id/terminate`, `/api/sessions/terminate-all` | Terminate active sessions |

## Tech Stack

- **Backend:** Go, Gin, SQLite (`go-sqlite3`)
- **Frontend:** Vanilla JS, custom CSS (zero CDN/runtime framework dependencies, strict CSP)
- **Sync engine:** [imapsync](https://imapsync.lamiral.info/)

## Project Structure

```
├── config/          # YAML and environment configuration
├── deploy/          # Systemd units, DavMail EWS config, and Docker Compose manifests
├── docs/screenshots # UI screenshots
├── internal/
│   ├── crypto/      # AES-256-GCM credential encryption
│   ├── i18n/        # EN/TR translations and error guidance
│   ├── imap/        # IMAP reachability, credential check, folder stats
│   ├── model/       # Shared domain, task, bulk job, session models
│   ├── store/       # SQLite persistence and schema migrations
│   ├── syncer/      # Worker pool, imapsync runner, progress parser, SSE hub
│   └── web/         # HTTP router, auth/CSRF/CSP middleware, handlers
├── logger/          # Structured logrus + lumberjack logging
├── static/          # Embedded CSS and JS
├── templates/       # Embedded HTML templates
└── main.go
```

## License

GPL-3.0

[contributors-shield]: https://img.shields.io/github/contributors/monobilisim/monomail-sync?style=for-the-badge
[contributors-url]: https://github.com/monobilisim/monomail-sync/graphs/contributors
[forks-shield]: https://img.shields.io/github/forks/monobilisim/monomail-sync?style=for-the-badge
[forks-url]: https://github.com/monobilisim/monomail-sync/network/members
[stars-shield]: https://img.shields.io/github/stars/monobilisim/monomail-sync?style=for-the-badge
[stars-url]: https://github.com/monobilisim/monomail-sync/stargazers
[issues-shield]: https://img.shields.io/github/issues/monobilisim/monomail-sync?style=for-the-badge
[issues-url]: https://github.com/monobilisim/monomail-sync/issues
[license-shield]: https://img.shields.io/github/license/monobilisim/monomail-sync?style=for-the-badge
[license-url]: https://github.com/monobilisim/monomail-sync/blob/master/LICENSE
