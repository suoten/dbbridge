<p align="center">
  <img src="https://img.shields.io/badge/Go-1.25+-00ADD8?logo=go&logoColor=white" alt="Go">
  <img src="https://img.shields.io/badge/Vue-3.5+-42b883?logo=vue.js&logoColor=white" alt="Vue">
  <img src="https://img.shields.io/badge/Wails-2.x-f6ad55?logo=Wails" alt="Wails">
  <img src="https://img.shields.io/badge/License-AGPLv3-blue.svg" alt="License">
  <img src="https://img.shields.io/badge/Platform-Windows%20%7C%20macOS%20%7C%20Linux-success" alt="Platform">
</p>

<p align="center">
  <a href="https://github.com/suoten/dbbridge/stargazers"><img src="https://img.shields.io/github/stars/suoten/dbbridge?style=social" alt="GitHub Stars"></a>
  <a href="https://gitee.com/suoten/dbbridge/stargazers"><img src="https://gitee.com/suoten/dbbridge/badge/star.svg?theme=dark" alt="Gitee Stars"></a>
  <a href="https://github.com/suoten/dbbridge/releases"><img src="https://img.shields.io/github/v/release/suoten/dbbridge" alt="GitHub Release"></a>
</p>

<p align="center">
  <img src="design/logo/wordmark.png" alt="DBBridge" width="520">
</p>

<p align="center"><strong>Database Migration Tool</strong></p>

<p align="center">
  <a href="README.md">简体中文</a> | <strong>English</strong>
</p>

> **Fill in the connection info, click "Start Migration" — heterogeneous database migration done in 5 minutes.**
>
> No JDK to install, no config files to write, no command line to type — **double-click to run, WYSIWYG**.

---

## 📖 What is DBBridge?

DBBridge is an **open-source, free, zero-dependency** database migration and SQL conversion tool.

Ever run into these scenarios?

| Pain Point | Traditional Way | With DBBridge |
|------------|-----------------|---------------|
| Client hands you a MySQL database, but you run PostgreSQL locally | Hand-editing SQL for half a day | Fill in two connections, one-click migration |
| A `.sql` backup file fails to import with syntax errors | Debugging syntax line by line | Parses SQL files, automatic dialect conversion |
| Need a test environment matching production schema | Hand-creating tables, easily missing some | Connect to source, one-click schema migration |
| China IT innovation projects: MySQL → DM/KingbaseES/openGauss | Vendor tools or manual editing | Native support for domestic databases |

**In one sentence: DBBridge makes moving data between databases simple.**

---

## ✨ Core Features

### 🎯 Extremely Easy — Up and Running in 5 Minutes
- **Graphical interface**: not a CLI tool, but a beautiful desktop app
- **Three-step migration**: fill in connections → pick tables → click migrate
- **Zero configuration**: no YAML/JSON config files needed
- **Real-time progress**: progress bar + detailed logs

### 🔌 Zero Dependencies — Single File, Ready to Run
- **No JDK required** (unlike DBeaver/Flyway/Liquibase)
- **No Python required** (unlike pgloader)
- **No runtime required** (unlike DBSwitch which needs a server + JVM)
- **Single file < 30MB**, download and double-click to run

### 🗄️ Wide Database Support

#### Phase 1: Mainstream Open Source
| Database | As Source | As Target |
|----------|:---------:|:---------:|
| **MySQL** (5.7/8.0+) | ✅ | ✅ |
| **PostgreSQL** (14/16/17+) | ✅ | ✅ |
| **SQLite** (3.x) | ✅ | ✅ |
| **MariaDB** | ✅ | ✅ |
| **OceanBase** (MySQL mode) | ✅ | ✅ |

#### Phase 2: Cloud-Native & China Domestic
| Database | As Source | As Target |
|----------|:---------:|:---------:|
| **TiDB** | ✅ | ✅ |
| **PolarDB** (MySQL-compatible) | ✅ | ✅ |
| **openGauss** | ✅ | ✅ |
| **Dameng DM8** | ✅ | ✅ |
| **KingbaseES** | ✅ | ✅ |
| **Amazon Aurora** (MySQL-compatible) | ✅ | ✅ |
| **CockroachDB** | ✅ | ✅ |
| **TimescaleDB** | ✅ | ✅ |

#### Phase 3: Commercial & NoSQL
| Database | As Source | As Target |
|----------|:---------:|:---------:|
| **Oracle** | ✅ | ✅ |
| **SQL Server (MSSQL)** | ✅ | ✅ |
| **IBM Db2** | ✅ | ✅ |
| **MongoDB** | ✅ | ✅ |
| **Redis** | ✅ | ✅ |
| **Cassandra** | ✅ | ✅ |
| **ScyllaDB** | ✅ | ✅ |
| **InfluxDB** | ✅ | ✅ |
| **TDengine** | ✅ | ✅ |
| **Apache IoTDB** (2.0.x table model) | ✅ | ✅ |

#### Phase 4: Desktop/File Databases
| Database | As Source | As Target |
|----------|:---------:|:---------:|
| **Microsoft Access** (.mdb/.accdb) | ✅ (Windows only) | ✅ (Windows only) |

> All 24 databases above support **any-to-any migration** (N × N combinations).
> NoSQL/time-series databases (MongoDB/Redis/Cassandra/ScyllaDB/InfluxDB/TDengine) interoperate with relational databases via semantic mapping.
> Apache IoTDB 2.0 table model also interoperates with relational databases through semantic mapping and supports both source and target roles.
> Microsoft Access is Windows-only (requires Microsoft Access Database Engine ODBC driver); Linux/macOS users should export .mdb/.accdb to SQLite or MySQL first.

#### Apache IoTDB (2.0.x table model)

- **Version and protocol**: Apache IoTDB 2.0.x table model (validated on 2.0.8, 2.0.10, and 2.0.12) through the official Go Native API. The default port is **6667** (not the REST port 18080). Set the database name to the IoTDB database; source accounts need read access and target accounts need write access. TLS certificate settings and multi-node NodeUrls are not exposed yet.
- **Scope**: Supported as both a migration **source and target**. The source side reads schemas, row counts, and data; the target side supports table creation, batch writes, and pre-migration backup/restore. IoTDB 1.3.x/tree model, incremental sync, SQL script conversion/dialect linting, triggers, and routines are not supported.
- **Source mapping**: TIME becomes TIMESTAMP and forms a composite key with all TAG columns; ATTRIBUTE/FIELD become ordinary nullable columns. STRING TAGs map to an indexable VARCHAR; other STRINGs map to TEXT, so target index key-length limits still apply to tag columns.
- **Target mapping**: The source table must have at least one TIMESTAMP/DATETIME column. The adapter uses a timestamp primary-key column as TIME when available, otherwise the first timestamp column. Other source primary-key columns become STRING TAGs and remaining columns become FIELD. Tables with generated columns or no timestamp column are rejected before DDL; tables with no FIELD column are rejected before writing data. Secondary indexes, foreign keys, and CHECK constraints are not recreated on the target.
- **Time precision**: The adapter reads IoTDB's server-side `timestamp_precision` (ms/us/ns) and passes it to target columns. MySQL targets use `TIMESTAMP(n)` / `DATETIME(n)`; precision above 6 fractional digits is rejected before DDL. When IoTDB is the target, its server precision must be at least the source precision; in DataOnly mode, a pre-existing target column with insufficient precision is rejected before writing.
- **Null tags**: IoTDB permits NULL tags, but this adapter rejects rows with a NULL primary-key tag and reports an explicit error instead of filling a value. Before any target data is written, all selected source tables are validated; keyset paging also treats NULLs as last, so batch size cannot skip null-tag rows and report success.
- **Transactions and backup**: IoTDB does not provide relational transactions, so a failed batch write may leave earlier batches applied. Use pre-migration backup and restore to recover. Target backups copy the table schema and data.

### 🛡️ Safe & Reliable
- **Automatic pre-migration backup**: same-name tables in the target are renamed with a `_bak_` prefix
- **One-click rollback**: unhappy with the migration? Restore from backup in one click
- **Transaction safety**: every batch is wrapped in a transaction, rollback on failure
- **Parameterized queries**: SQL injection prevention
- **Log redaction**: passwords never appear in any log

### ⚡ Trigger & Stored Procedure Migration
- **Automatic trigger conversion**: MSSQL `inserted/deleted` → MySQL `NEW/OLD`, syntax adapted to target dialect
- **Stored procedure conversion**: T-SQL → MySQL/PLpgSQL, `@variables` → local variable declarations, etc.
- **CHECK constraint migration**: CHECK constraints in table schemas migrate to the target too
- **Multi-dialect**: triggers and stored procedures convert between MSSQL, MySQL, and PostgreSQL

> ⚠️ Trigger/stored-procedure conversion is syntax-level; complex business logic may need manual touch-ups.
> Failed items are listed in the migration report for easy locating and fixing.

### 📊 Migration Report
- Success/failure table counts
- Per-table row comparison
- Duration stats
- Failure details
- Migration history (persisted in local SQLite)

### 🔄 Incremental Sync (PG → PG)
- **Watermark polling**: moves data incrementally by an `updated_at`-style timestamp column (or auto-increment PK) — no `wal_level=logical` or other special configuration needed
- **Partitioned tables supported natively**: SELECT on the parent table covers all partitions automatically; INSERT on the parent routes to partitions automatically; partition structure (incl. multi-level) is recreated automatically
- **First run = full baseline**: empty watermark triggers a full sync; UPSERT idempotency makes replays safe
- **Continuous polling**: with `syncIntervalSec > 0`, keeps chasing increments on an interval; watermarks persist in the target's `_dbbridge_sync_state` table
- **Multi-table concurrency**: shares table selection, schema mapping, and concurrency settings with full migration

> ⚠️ Inherent limits of the watermark approach: DELETEs on the source are not synced; UPDATEs that don't touch the increment column go unnoticed.
> Business tables should carry an `updated_at` timestamp column that gets refreshed on update. Near-real-time CDC (logical replication) is on the roadmap.

#### Choosing the Increment Column (by Table Type)

The increment column determines which changes incremental sync can "see" — a wrong choice silently loses data:

| Increment Column | Captures | Misses | Best For |
|------------------|----------|--------|----------|
| `updated_at` / `last_modified_date` (timestamp) | Inserts + updates | Manual corrections that rewrite timestamps back in time | **Tables with business updates** (orders, configs, status workflows) |
| Auto-increment PK `id` | Inserts only | **All UPDATEs** (the id never changes when a row is edited, so post-watermark scans never see it) | **Append-only tables** (logs, raw messages, time-series — write once, never edit) |
| No increment column but has PK | Chunk-hash repair: catches updates, slower | DELETE | Fallback when neither timestamp nor auto-increment exists |

Rule of thumb: **if rows get updated → you must use a timestamp column** (otherwise order status changes never reach the target);
**if truly append-only → auto-increment PK is simpler** (immune to business rewrites and clock skew).
When unsure, run the "Detect Increment Capability" pre-check — suggestions adapt to table-name patterns (log/message/history, etc.).

### 🧰 Companion Toolbox

Moving data is just step one — DBBridge ships 6 companion tools for the "apps must change too" part:

| Tool | Problem It Solves | Key Features |
|------|-------------------|--------------|
| **SQL Script Conversion** | Legacy `.sql` scripts fail to import into the new database | mysqldump-style parsing, structured DDL/INSERT conversion; expression-level safe rewriting for business SQL (`TOP n→LIMIT n`, `GETDATE()→NOW()`, `ISNULL→COALESCE`, identifier quoting) |
| **SQL Dialect Linter** | Hard-coded business SQL incompatible with the new database | Incompatibility list by line/column (error/warning/advice + fixes); no false positives in strings/comments; reports only, never rewrites |
| **Pre-Cutover Data Validation** | Migration done — but is the data actually correct? | Row-count comparison + per-PK sampled field-by-field comparison (float tolerance / timestamp normalization), read-only throughout |
| **Schema Compatibility Check** | Is the target schema complete after migration? | Column completeness / type semantics / nullability / defaults / auto-increment / indexes / foreign keys / charset — missing indexes and FKs named explicitly |
| **Migration Guide** | Estimate "how much app code changes" up front | Type-mapping diff list, trigger/stored-procedure conversion rehearsal (auto vs. manual), target dialect semantics — read-only metadata |
| **Connection String Generator** | Post-cutover connection strings in every language | One-click Java JDBC / Python SQLAlchemy / Go DSN / PHP PDO / Node.js templates; honestly documents driver sourcing for niche pairs like Dameng, no guessing |

> All inspection/validation/rehearsal features are **read-only**; rewrite features only do semantically equivalent safe substitutions.
> Anything that can't be safely rewritten goes to the report for human review — never guessed.

<details>
<summary>📖 Headless REST API (Linux server mode)</summary>

When running with `--web` on Linux servers, a REST API is available alongside the web UI for CI/CD integration:

```
GET  /api/health                 Health check
GET  /api/version                Version info
GET  /api/databases              Supported databases
POST /api/test-connection        Test connection {ConnectionConfig}
POST /api/tables                 Table list {ConnectionConfig}
POST /api/schema                 Table schema {config, table}
POST /api/migrate                Migrate (blocking) {MigrationConfig}
POST /api/cancel                 Cancel migration
GET  /api/status                 Migration status
GET  /api/backups                Backup table list {config}
POST /api/backups/restore        Restore backups {config, backupName|backupNames}
POST /api/backups/delete         Delete backup {config, backupName}
POST /api/convert-sql            SQL script conversion {sourceDialect, targetDialect, sql}
POST /api/lint-sql               SQL dialect lint {sourceDialect, targetDialect, sql}
POST /api/validate               Pre-cutover data validation {source, target, tables?, sampleSize?}
POST /api/guide                  Migration guide {config, targetDialect, tables?}
POST /api/compat                 Schema compatibility check {source, target, tables?}
POST /api/connstr                Connection string generation {ConnectionConfig}
```

</details>

---

## 🚀 Quick Start

### Option 1: Windows (Simplest)

1. Download `dbbridge-x.y.z-windows-amd64.zip` from [Releases](https://github.com/suoten/dbbridge/releases)
2. Extract and double-click `dbbridge.exe`
3. Fill in source and target connection info
4. Click "Start Migration" — done!

> 🎉 No JDK, Python, or other runtimes to install.
>
> ⚠️ **Windows note**: DBBridge is a WebView2-based desktop app. Windows 10/11 usually ships with WebView2 runtime;
> if the app crashes on launch, install the [WebView2 Runtime](https://developer.microsoft.com/microsoft-edge/webview2/) and retry.

### Option 2: macOS

1. Download the macOS build from [Releases](https://github.com/suoten/dbbridge/releases)
2. Extract and drag to Applications
3. Open and run — same as above: fill connections → migrate

### Option 3: Linux Server Deployment (Release Package)

**Simplest way** — download the release package, extract, run install.sh:

```bash
# 1. Download release package (x86_64 server)
wget https://github.com/suoten/dbbridge/releases/latest/download/dbbridge-2.5.4-linux-amd64.zip

# ARM64 servers (Kunpeng/Phytium/Kylin):
# wget https://github.com/suoten/dbbridge/releases/latest/download/dbbridge-2.5.4-linux-arm64.zip

# 2. Extract
unzip dbbridge-2.5.4-linux-amd64.zip

# 3. Run install script
sudo bash install.sh
```

After installation:
- 🌐 Web UI: `http://SERVER_IP:8989`
- 📂 Install directory: `/opt/dbbridge`
- 📋 Log file: `/var/log/dbbridge/dbbridge.log`
- 🔄 Service management: `systemctl start/stop/restart dbbridge`
- 🗑️ Uninstall: `sudo bash /opt/dbbridge/uninstall.sh` or `sudo bash uninstall.sh`

<details>
<summary>📖 Install script parameters (click to expand)</summary>

```bash
# Custom port
DBBRIDGE_PORT=9000 sudo bash install.sh

# Uninstall
sudo bash uninstall.sh
```

</details>

<details>
<summary>📖 One-line install (curl pipe mode)</summary>

If the binary is already on the server, install in one line:

```bash
curl -fsSL <your-download-url>/install.sh | sudo bash
```

Or specify the port via environment variable:

```bash
curl -fsSL <your-download-url>/install.sh | DBBRIDGE_PORT=9000 sudo bash
```

</details>

### Option 4: BaoTa Panel + Reverse Proxy

If you manage your server with the **BaoTa panel**, DBBridge ships a one-click reverse proxy script:

```bash
# 1. Install DBBridge first (see Option 3)

# 2. Run the BaoTa reverse proxy script
sudo bash /opt/dbbridge/baota-proxy.sh
```

The script walks you through:
1. Entering the domain to bind (e.g. `db.yourdomain.com`)
2. Confirming the DBBridge port (default 8989)
3. Auto-writing the Nginx reverse proxy config
4. Auto-reloading Nginx

<details>
<summary>📖 Manual BaoTa reverse proxy config</summary>

1. **BaoTa Panel → Websites → Add Site**
   - Domain: `db.yourdomain.com`
   - Type: static

2. **Site Settings → Config file**, add inside the `server { }` block:

```nginx
location / {
    proxy_pass http://127.0.0.1:8989;
    proxy_set_header Host $host;
    proxy_set_header X-Real-IP $remote_addr;
    proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
    proxy_set_header X-Forwarded-Proto $scheme;

    # WebSocket support (real-time migration progress)
    proxy_http_version 1.1;
    proxy_set_header Upgrade $http_upgrade;
    proxy_set_header Connection "upgrade";

    # Timeouts (large tables take a while)
    proxy_connect_timeout 60s;
    proxy_send_timeout 300s;
    proxy_read_timeout 300s;

    proxy_buffering off;
    proxy_cache off;
}
```

3. **Save → Restart Nginx**

4. **(Optional) SSL cert**: Site Settings → SSL → Let's Encrypt → Apply

</details>

> Full Nginx config template: [`deploy/baota-nginx.conf`](deploy/baota-nginx.conf).

---

## 🖥️ Packaging (make-release.ps1)

If you're a developer building multi-platform releases yourself, `make-release.ps1` does it in one shot:

```powershell
# Default version 2.0.0
powershell -ExecutionPolicy Bypass -File make-release.ps1

# Custom version
powershell -ExecutionPolicy Bypass -File make-release.ps1 -Version 2.0.0
```

The script automatically:
1. **Builds the frontend** (Vue3 → `frontend/dist/`)
2. **Compiles multi-platform binaries**
   - Linux amd64/arm64: `CGO_ENABLED=0` pure-Go cross compile (headless Web mode, no GCC needed)
   - Windows amd64: `wails build` (full desktop app with WebView2 frontend assets)
3. **Packages release zips**
   - Linux: binary + install.sh + uninstall.sh + baota-proxy.sh + baota-nginx.conf + README
   - Windows: DBBridge.exe + README + appicon.png
4. **Generates SHA256 checksum file**

Artifacts land in `release/`:
```
release/
├── dbbridge-x.y.z-linux-amd64.zip
├── dbbridge-x.y.z-linux-arm64.zip
├── dbbridge-x.y.z-windows-amd64.zip
└── checksums.txt
```

> **Why no CGO on Linux?** DBBridge uses `modernc.org/sqlite` (pure-Go SQLite) with no C dependencies,
> so Linux builds cross-compile with `CGO_ENABLED=0`, no GCC required.
>
> **Why wails build on Windows?** The Wails desktop app depends on the WebView2 runtime;
> `wails build` produces the complete desktop app with embedded frontend assets. Users need WebView2 runtime
> (usually preinstalled on Windows 10/11; downloadable from [Microsoft](https://developer.microsoft.com/microsoft-edge/webview2/) if missing).

---

## 🔧 Building from Source (Development)

To compile from source (developers or security review):

### Prerequisites

| Tool | Version | Notes |
|------|---------|-------|
| **Go** | 1.25+ | Backend language |
| **Node.js** | 18+ | Frontend build |
| **Wails CLI** | v2.10+ | Desktop framework (dev mode) |

> **No GCC/CMake needed** — DBBridge uses pure-Go SQLite, no CGO compilation.

### Development Mode

```bash
# 1. Clone
git clone https://github.com/suoten/dbbridge.git
cd dbbridge

# 2. Install Wails CLI
go install github.com/wailsapp/wails/v2/cmd/wails@latest

# 3. Dev mode (hot reload)
wails dev

# 4. Build desktop GUI
wails build
```

### Pure-Go Build (for Linux server deployment)

```bash
# Frontend
 cd frontend && npm install && npm run build && cd ..

# Linux amd64
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -ldflags "-s -w" -o dbbridge .

# Linux arm64 (China IT innovation / ARM servers)
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -ldflags "-s -w" -o dbbridge .
```

> ⚠️ For the Windows desktop app use `wails build -platform windows`, not plain `go build`.
> A plain `go build` exe lacks Wails desktop runtime initialization and may fail to start.

<details>
<summary>📖 Wails desktop builds per platform</summary>

```bash
# Windows
wails build -platform windows

# macOS (Universal Binary)
wails build -platform darwin/universal

# Linux (amd64)
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 wails build -platform linux/amd64

# Linux (arm64 - China IT innovation / ARM servers)
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 wails build -platform linux/arm64
```

</details>

---

## 📱 User Guide (Step by Step)

### Step 1: Configure the Source Database

Open DBBridge, go to "Configure Connections" in the left sidebar:

1. **Pick the database type**: MySQL / PostgreSQL / SQLite / ...
2. **Fill in connection info**:
   - Host (e.g. `127.0.0.1`)
   - Port (e.g. MySQL default `3306`)
   - Username / Password
   - Database name
3. **Click "Test Connection"** to verify

### Step 2: Pick Tables to Migrate

1. Once connected, the table list loads automatically
2. **Check** the tables to migrate (all selected by default)
3. Use the search box to filter quickly

### Step 3: Configure the Target Database

1. Pick the database type + fill in connection info
2. **Test Connection**

### Step 4: Configure Migration Options

| Option | Description | Suggestion |
|--------|-------------|------------|
| Batch size | Rows per write batch | 5000 (default) |
| Table concurrency | Tables migrated in parallel | 4 (default) |
| Structure only | Skip data | Good for test environments |
| Data only | Skip schema | When target tables exist |
| Drop existing target tables | DROP then recreate | ✅ Recommended |
| Backup before migration | Auto-backup target tables | ✅ Recommended |
| Auto-rollback | Restore on failure | ✅ Recommended |

### Step 5: Click "Start Migration"

- Real-time progress bar
- Detailed logs
- Report when done
- Not satisfied? → One-click rollback in "Backup Management"

### Step 6 (Recommended): Pre-Cutover Validation

Migration done — don't switch apps yet:

1. **Data Validation** page: "Load source tables" → select all → "Start Validation" — confirm row counts and sampled comparisons all match
2. **Schema Compatibility Check**: confirm no missing columns/indexes/FKs
3. **Migration Guide**: see which triggers/stored procedures need manual work, and type-mapping diffs
4. Paste business SQL into the **SQL Tools** page for linting, fix line by line

---

## 📂 Project Structure

```
DBBridge/
├── app.go                      # Wails binding layer (frontend entry points)
├── main.go                     # Program entry
├── go.mod                      # Go module definition
├── wails.json                  # Wails config
├── make-release.ps1            # One-shot release packaging script
├── install.sh                  # Source install script (auto-installs Go/Node/Wails and builds)
├── deploy/                     # Deployment configs (shipped in release zips)
│   ├── install.sh              # Release package install script
│   ├── uninstall.sh            # Uninstall script
│   ├── baota-nginx.conf        # BaoTa Nginx reverse proxy template
│   ├── baota-proxy.sh          # BaoTa reverse proxy auto-config script
│   └── dbbridge.service        # systemd service template
├── internal/                   # Backend core logic
│   ├── adapter/                # Database adapters (one dir per database)
│   │   ├── mysql/
│   │   ├── postgres/
│   │   ├── sqlite/
│   │   ├── mariadb/
│   │   ├── oceanbase/
│   │   ├── tidb/
│   │   ├── opengauss/
│   │   ├── dameng/
│   │   ├── kingbase/
│   │   ├── cockroachdb/
│   │   ├── mysqlcompat/        # MySQL-compatible protocol shared logic
│   │   └── pgcompat/           # PG-compatible protocol shared logic
│   ├── converter/              # DDL/data converters
│   ├── orchestrator/           # Migration orchestrator (scheduling core)
│   ├── migrator/               # Migration executor
│   ├── parser/                 # SQL file parser
│   ├── sqlexpr/                # Expression-level safe SQL rewriting
│   ├── sqllint/                # SQL dialect lint engine
│   ├── webserver/              # Headless REST API server (Linux --web mode)
│   ├── history/                # Migration history
│   ├── service/                # Business services (convert/lint/validate/guide/compat/connstr)
│   ├── typeconv/               # Type mapping
│   ├── logger/                 # Logging
│   ├── progress/               # Progress tracking
│   └── config/                 # Config management
├── pkg/                        # Public packages (adapter interfaces + types)
│   ├── adapter.go
│   └── types.go
├── frontend/                   # Vue3 frontend
│   ├── src/
│   │   ├── App.vue            # Main UI
│   │   └── components/         # Components
│   │       ├── ConnectionForm.vue
│   │       ├── ProgressPanel.vue
│   │       ├── MigrationReport.vue
│   │       ├── BackupManager.vue
│   │       ├── MigrationHistory.vue
│   │       ├── SqlTools.vue         # SQL conversion + dialect lint
│   │       ├── DataValidator.vue    # Data validation + schema compatibility
│   │       ├── MigrationGuide.vue   # Migration guide
│   │       └── ConnStrings.vue      # Connection strings
│   ├── package.json
│   └── vite.config.ts
└── build/                      # Build artifacts
    └── windows/
        ├── icon.ico
        └── installer/          # NSIS installer
```

---

## 🔧 Service Management Commands

After deploying to a Linux server:

```bash
# Start
sudo systemctl start dbbridge

# Stop
sudo systemctl stop dbbridge

# Restart
sudo systemctl restart dbbridge

# Status
sudo systemctl status dbbridge

# Live logs
sudo journalctl -u dbbridge -f

# Or the log file
tail -f /var/log/dbbridge/dbbridge.log

# Enable on boot
sudo systemctl enable dbbridge

# Disable on boot
sudo systemctl disable dbbridge
```

---

## ❓ FAQ

<details>
<summary><b>Q: On Windows: "missing DLL", crashes on launch, or "not a valid Win32 program"?</b></summary>

DBBridge is a WebView2-based desktop app and needs the **WebView2 runtime**:

1. **Windows 10/11 usually has it preinstalled** — most users need nothing
2. If it crashes on launch, install the [WebView2 Runtime](https://developer.microsoft.com/microsoft-edge/webview2/)
3. Make sure you downloaded the Windows build of `DBBridge.exe` (not the Linux one)
4. Still failing? You may be missing the Visual C++ runtime — install [VC++ Redistributable](https://aka.ms/vs/17/release/vc_redist.x64.exe)
</details>

<details>
<summary><b>Q: macOS says "cannot verify developer" or "damaged"?</b></summary>

Open "System Settings → Privacy & Security" and click "Open Anyway".
Or in a terminal:
```bash
xattr -cr /Applications/DBBridge.app
```
</details>

<details>
<summary><b>Q: Linux install script errors with "binary not found"?</b></summary>

Make sure you downloaded the complete release package (zip) and that `install.sh` and the `dbbridge` binary sit in the same directory after extraction.

```bash
# Correct flow
wget <download-url>/dbbridge-x.y.z-linux-amd64.zip
unzip dbbridge-x.y.z-linux-amd64.zip
cd dbbridge-x.y.z-linux-amd64
sudo bash install.sh
```

If installing from source, use the `install.sh` in the project root (it auto-installs Go/Node and builds).
</details>

<details>
<summary><b>Q: Migrating large tables is slow?</b></summary>

Tune the migration options:
1. Increase batch size: e.g. 10000–50000
2. Increase table concurrency: e.g. 8
3. Disable "backup before migration" (if you're sure you don't need rollback)
4. Ensure good network connectivity between source and target
</details>

<details>
<summary><b>Q: 502 Bad Gateway behind BaoTa reverse proxy?</b></summary>

1. Check the service is running: `systemctl status dbbridge`
2. Check port consistency: the `proxy_pass` port must match DBBridge's running port
3. Check the firewall: `ufw allow 8989/tcp` or `firewall-cmd --add-port=8989/tcp --permanent`
4. Check logs: `tail -f /var/log/dbbridge/dbbridge.log`
</details>

<details>
<summary><b>Q: Connecting to domestic databases (Dameng/KingbaseES) fails?</b></summary>

These need extra configuration:
- **Dameng DM8**: make sure `dm.ini` has `PORT = 5236` and the user has query privileges
- **KingbaseES**: default port `54321`; make sure it listens on non-localhost
- If it still fails, file an Issue with the database version and error message
</details>

<details>
<summary><b>Q: The migration was interrupted — will I lose data?</b></summary>

No. If "backup before migration" was enabled:
1. Same-name tables in the target were auto-backed up with a `_bak_` prefix
2. Successfully written tables stay in the target
3. Failed tables can be restored from "Backup Management"
4. Re-running with "drop existing" rewrites them cleanly

Additionally, with v2.4.0+ the incremental sync feature supports checkpoint resumption:
interrupted baselines resume from where they stopped instead of starting over.
</details>

---

## 🆚 How It Compares

| Dimension | **DBBridge** | DBSwitch | Navicat | DBeaver | DataX |
|-----------|:----------:|:--------:|:-------:|:-------:|:-----:|
| **Single-file, zero deps** | ✅ | ❌ Needs JVM | ❌ Heavy installer | ❌ Needs JDK | ❌ Needs JDK |
| **Graphical UI** | ✅ Desktop | ✅ Web | ✅ Desktop | ✅ Desktop | ❌ |
| **Cross-database migration** | ✅ 23+ | ✅ 20+ | Limited | ❌ No | Limited |
| **SQL file input** | ✅ Core feature | ❌ | ❌ | Execute only | ❌ |
| **China domestic databases** | ✅ Focus | ✅ | Limited | Limited | Limited |
| **Backup & rollback** | ✅ | ❌ | ❌ | ❌ | ❌ |
| **Incremental sync** | ✅ Watermark + checkpoint resume | ✅ | Paid | ❌ | ❌ |
| **Learning curve** | ⭐ Minimal | Medium | Medium | Medium | High |
| **Open source & free** | ✅ AGPLv3 | ✅ GPLv3 | ❌ | ✅ | ✅ |

---

## 🤝 Contributing

Issues and PRs welcome!

- **Bug reports**: [Open an Issue](https://github.com/suoten/dbbridge/issues/new?labels=bug)
- **Feature requests**: [Open an Issue](https://github.com/suoten/dbbridge/issues/new?labels=enhancement)
- **Code contributions**: Fork → feature branch → PR
- **New adapters**: see `internal/adapter/mysql/adapter.go` as the reference implementation

### Development Environment

```bash
# Clone
git clone https://github.com/suoten/dbbridge.git
cd dbbridge

# Install Wails CLI
go install github.com/wailsapp/wails/v2/cmd/wails@latest

# Dev mode (hot reload)
wails dev

# Build desktop release
wails build

# Package multi-platform releases (Windows PowerShell)
powershell -ExecutionPolicy Bypass -File make-release.ps1 -Version 2.0.0
```

---

## 📄 License

This project is licensed under [AGPLv3](LICENSE).

- ✅ Personal use, learning, research: **free**
- ✅ Internal enterprise use: **free**
- ✅ Community contributions: **welcome**
- ⚠️ Commercial redistribution / SaaS offerings: contact for a commercial license

---

## 📞 Contact

- **GitHub**: [https://github.com/suoten/dbbridge](https://github.com/suoten/dbbridge)
- **Gitee**: [https://gitee.com/suoten/dbbridge](https://gitee.com/suoten/dbbridge)
- **Issues**: [https://github.com/suoten/dbbridge/issues](https://github.com/suoten/dbbridge/issues)
- **QQ Group**: [1098728913](https://qm.qq.com/q/1098728913) (discussions, bug reports, feature requests — Chinese OK)

---

## 🙏 Acknowledgements

- [Wails](https://wails.io) — Go + Web tech desktop apps
- [Vue.js](https://vuejs.org) — Progressive JavaScript framework
- [Lucide Icons](https://lucide.dev) — Beautiful open-source icons
- [go-sql-driver/mysql](https://github.com/go-sql-driver/mysql) — MySQL driver
- [jackc/pgx](https://github.com/jackc/pgx) / [lib/pq](https://github.com/lib/pq) — PostgreSQL drivers
- [modernc.org/sqlite](https://gitlab.com/cznic/sqlite) — Pure-Go SQLite
- [apache/iotdb-client-go](https://github.com/apache/iotdb-client-go) — Apache IoTDB Go Native API

---

<div align="center">

### Database migration, one click away

**Making data flow between databases simple**

⭐ If DBBridge helps you, please give it a star!

</div>
