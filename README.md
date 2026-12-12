# Cloudflare GSLB

A Global Server Load Balancing (GSLB) system that provides health checks and automatic failover for Cloudflare DNS records.

## Features

- Health checks for A, AAAA, and CNAME records
- HTTPS health checks (with customizable paths and hostnames)
- HTTP health checks (with customizable paths and hostnames)
- ICMP health checks
- Automatic DNS record replacement upon anomaly detection
- Configurable check intervals
- Priority-based failover with explicit priority levels (higher value = higher priority)
- DNS round-robin across multiple IPs at the same priority level
- Cloudflare proxy settings for each origin
- One-shot mode for batch health checks via CLI or Docker container
- **Multiple zone support** - Monitor and manage DNS records across multiple Cloudflare zones
- **Configuration migration tool** - Convert legacy configs to the new priority-based format
- **Failover notifications** - Send notifications to Slack and Discord webhooks when failover events occur

## CNAME priority failover

[CNAME failover](docs/cname-failover.md) selects a healthy DNS destination by
priority and updates an existing CNAME. Destinations can be ordinary hostnames,
provider aliases, or Cloudflare Tunnel UUID hostnames. Both DNS-only and proxied
records are supported. Start with `config.cname.json.example`.

The optional [Tunnel replica supervisor](docs/tunnel-replica.md) independently
starts and stops `cloudflared` based on local application readiness. It is separate
from DNS selection. See [shared Tunnel example](docs/tunnel-groups.md) for one use
of the generic CNAME feature. Existing A/AAAA origins remain supported.

## Installation

```bash
git clone https://github.com/bootjp/cloudflare-gslb.git
cd cloudflare-gslb
go build -o gslb ./cmd/gslb
```

## Configuration

Cloudflare GSLB supports both **JSON** and **YAML** configuration file formats. You can use whichever format you prefer.

The long-running `gslb` command also accepts `GSLB_HEALTH_TIMEOUT_OVERRIDES`
as a JSON object keyed by origin name, for example
`{"misskey.bootjp.me":10}`. Each value is a timeout in seconds from 1 to 300.
This overrides only the named origin's `health_check.timeout` after loading
the configuration file. Invalid JSON, an unknown origin, or an out-of-range
value causes startup to fail. This lets a deployment keep non-secret timeout
policy in Git while loading credentials from a Kubernetes Secret.

Failed HTTP(S) checks include `phase`, `elapsed_ms`, `connect_ms`, `tls_ms`,
and `first_byte_ms` in the log and in failover notifications. A value of `-1`
means that phase did not finish. `connect` identifies TCP connection failures,
`tls_handshake` identifies TLS failures, and `response_headers` means the
connection was established but no HTTP response headers arrived before the
deadline. A successful check that takes at least 80% of its configured timeout
is logged as `Health probe slow`. These timings describe what the checker saw;
compare the same UTC instant with the public proxy access log to separate the
public network path from proxy and upstream delays. Request headers and their
values are never included in these diagnostics.

### JSON Configuration

Copy `config.json.example` to create `config.json` and configure the necessary settings.
This example includes A, AAAA, and CNAME origins. For a CNAME-only configuration,
use `config.cname.json.example`; for Cloudflare Tunnel destinations, use
`config.tunnels.json.example`. Both focused examples start with `dry_run: true`;
set it to `false` only after verifying probes and DNS ownership.
Replace or remove the example webhook entries before running the monitor.

```bash
cp config.json.example config.json
```

### YAML Configuration

Alternatively, `config.yaml.example` shows the same A, AAAA, and CNAME origins in YAML:

```bash
cp config.yaml.example config.yaml
```

Example configuration file:

```json
{
  "cloudflare_api_token": "YOUR_CLOUDFLARE_API_TOKEN",
  "check_interval_seconds": 60,
  "cloudflare_zones": [
    {
      "zone_id": "YOUR_CLOUDFLARE_ZONE_ID_1",
      "name": "example.com"
    },
    {
      "zone_id": "YOUR_CLOUDFLARE_ZONE_ID_2",
      "name": "example.org"
    }
  ],
  "notifications": [
    {
      "type": "slack",
      "webhook_url": "https://hooks.slack.com/services/YOUR/SLACK/WEBHOOK"
    },
    {
      "type": "discord",
      "webhook_url": "https://discord.com/api/webhooks/YOUR/DISCORD/WEBHOOK"
    }
  ],
  "origins": [
    {
      "name": "www.example.com",
      "zone_name": "example.com",
      "record_type": "A",
      "health_check": {
        "type": "https",
        "endpoint": "/health",
        "host": "www.example.com",
        "timeout": 5,
        "headers": {
          "X-Health-Check": "gslb"
        }
      },
      "priority_levels": [
        {
          "priority": 100,
          "ips": [
            "192.168.1.1",
            "192.168.1.2"
          ]
        },
        {
          "priority": 50,
          "ips": [
            "192.168.1.3",
            "192.168.1.4"
          ]
        }
      ],
      "proxied": true,
      "return_to_priority": true
    },
    {
      "name": "api.example.com",
      "zone_name": "example.com",
      "record_type": "A",
      "health_check": {
        "type": "http",
        "endpoint": "/status",
        "host": "api.example.com",
        "timeout": 5,
        "headers": {
          "X-Health-Check": "gslb"
        }
      },
      "priority_levels": [
        {
          "priority": 100,
          "ips": [
            "10.0.0.1"
          ]
        },
        {
          "priority": 50,
          "ips": [
            "10.0.0.2",
            "10.0.0.3"
          ]
        }
      ],
      "proxied": true,
      "return_to_priority": true
    },
    {
      "name": "ipv6.example.org",
      "zone_name": "example.org",
      "record_type": "AAAA",
      "health_check": {
        "type": "icmp",
        "timeout": 5
      },
      "priority_levels": [
        {
          "priority": 100,
          "ips": [
            "2001:db8::1"
          ]
        },
        {
          "priority": 50,
          "ips": [
            "2001:db8::2",
            "2001:db8::3",
            "2001:db8::4"
          ]
        }
      ],
      "proxied": false,
      "return_to_priority": true
    },
    {
      "name": "app.example.com",
      "zone_name": "example.com",
      "record_type": "CNAME",
      "proxied": false,
      "return_to_priority": true,
      "health_check": {
        "type": "url",
        "timeout": 5
      },
      "cname_targets": [
        {
          "name": "primary",
          "priority": 100,
          "target": "primary.example.net",
          "probe_url": "https://primary.example.net/healthz"
        },
        {
          "name": "backup",
          "priority": 0,
          "target": "backup.example.org",
          "probe_url": "https://backup.example.org/healthz"
        }
      ]
    }
  ]
}
```

### Configuration Options

- `dry_run` (optional, default `false`): Read DNS and probe candidates without updating records or sending notifications
- `cloudflare_api_token`: Cloudflare API token
- `check_interval_seconds`: Health check interval (in seconds)
- `cloudflare_zones`: Array of Cloudflare zones to manage
  - `zone_id`: Cloudflare zone ID
  - `name`: A name to identify this zone (used in `zone_name` field of origins)
- `notifications` (optional): Array of notification configurations for failover events
  - `type`: Notification type (`slack` or `discord`)
  - `webhook_url`: Webhook URL for the notification service
- `origins`: Array of origin configurations
  - `name`: Fully qualified DNS record name (for example, `app.example.com`)
  - `zone_name`: The name of the zone this record belongs to (must match one of the names in `cloudflare_zones`)
  - `record_type`: DNS record type (`A`, `AAAA`, or `CNAME`). CNAME origins use `cname_targets`
  - `health_check`: Health check configuration
    - `type`: Health check type (`http`, `https`, `icmp`, or `url` for CNAME probes)
    - `endpoint`: HTTP/HTTPS endpoint path
    - `host`: HTTP/HTTPS host header
    - `timeout`: Health check timeout in seconds
    - `insecure_skip_verify`: Skip TLS verification for HTTPS checks
    - `headers`: Additional HTTP headers to include with health check requests
  - `cname_targets`: CNAME candidates, each with a unique `name`, `priority`, DNS `target`, and fixed HTTPS `probe_url`. The `name` is the human-readable label shown in notifications; for a Tunnel destination, set it to the Tunnel name (see [CNAME configuration](docs/cname-failover.md))
  - `priority_levels`: Priority-based IP groups (higher `priority` values are preferred)
    - `priority`: Priority value (higher = higher priority)
    - `ips`: List of IPs for DNS round-robin at that priority level
  - `proxied`: Whether to enable Cloudflare proxy for this record
  - `return_to_priority`: Whether to return to priority IPs when they become healthy again

### Backward Compatibility

For backward compatibility, you can still use the old configuration format with a single zone:

```json
{
  "cloudflare_api_token": "YOUR_CLOUDFLARE_API_TOKEN",
  "cloudflare_zone_id": "YOUR_CLOUDFLARE_ZONE_ID",
  "check_interval_seconds": 60,
  "origins": [
    ...
  ]
}
```

When using the old format, all origins will be associated with the single zone specified by `cloudflare_zone_id`.

Legacy `priority_failover_ips` and `failover_ips` fields are still supported, but they are deprecated in favor of `priority_levels`.

### Migration Guide

Use the migration tool to convert legacy configurations (single zone or legacy failover IP fields) into the new `priority_levels` structure:

```bash
go build -o gslb-migrate ./cmd/migrate
./gslb-migrate -config config.json -out config.migrated.json
```

The generated file will include explicit `priority_levels` with default priorities:
- `priority_failover_ips` → priority `100`
- `failover_ips` → priority `0`

### Priority Levels Behavior

When `priority_levels` are configured, the system behaves as follows:

1. It selects the highest priority level that has at least one healthy IP
2. Only healthy IPs at the selected priority level are published for DNS round-robin
3. It moves to a lower priority only when no IP at the current priority level is healthy
4. A recovered IP is added back at the current level; with `return_to_priority: true`, the system also moves back to higher levels once they have a healthy IP

### Utilizing Priority Levels

By combining multiple priority levels, you can optimize resource efficiency as follows:

1. During normal operation, traffic is directed to the highest priority IPs (e.g., dedicated servers with fixed pricing)
2. During outages, traffic is directed to lower priority IPs (e.g., cloud VMs with pay-as-you-go pricing)
3. When higher priority IPs recover, traffic automatically returns to them (if `return_to_priority: true`)

This approach offers the following benefits:
- Cost optimization during normal operation (prioritizing fixed-cost resources)
- Availability assurance during outages (backup with pay-as-you-go resources)
- Reduced operational burden with automatic failback upon recovery

### About Proxy Settings

You can specify Cloudflare proxy settings individually for each origin:

- With proxy enabled (`"proxied": true`):
  - Traffic passes through Cloudflare's network
  - Cloudflare security protections (WAF, DDoS protection, etc.) are applied
  - The origin server's IP address is masked
  - Modern protocols like HTTP/2 and TLS 1.3 become available

- With proxy disabled (`"proxied": false`):
  - Traffic is sent directly to the origin server
  - Cloudflare security protections are not applied
  - The origin server's IP address is exposed
  - Suitable when using ICMP health checks or when direct connections are required

### Notifications

Cloudflare GSLB supports sending notifications when failover events occur. This feature helps you stay informed about infrastructure health and failover activities in real-time.

#### Supported Notification Services

- **Slack**: Send notifications to Slack channels via webhook
- **Discord**: Send notifications to Discord channels via webhook

#### Setting Up Notifications

##### Slack

1. Create a Slack webhook URL:
   - Go to your Slack workspace settings
   - Navigate to "Apps" → "Incoming Webhooks"
   - Create a new webhook and select the channel
   - Copy the webhook URL

2. Add the webhook URL to your `config.json`:
   ```json
   "notifications": [
     {
       "type": "slack",
       "webhook_url": "https://hooks.slack.com/services/YOUR/SLACK/WEBHOOK"
     }
   ]
   ```

##### Discord

1. Create a Discord webhook URL:
   - Open your Discord server settings
   - Navigate to "Integrations" → "Webhooks"
   - Create a new webhook and select the channel
   - Copy the webhook URL

2. Add the webhook URL to your `config.json`:
   ```json
   "notifications": [
     {
       "type": "discord",
       "webhook_url": "https://discord.com/api/webhooks/YOUR/DISCORD/WEBHOOK"
     }
   ]
   ```

#### Multiple Notification Channels

You can configure multiple notification channels simultaneously. The system will send notifications to all configured channels:

```json
"notifications": [
  {
    "type": "slack",
    "webhook_url": "https://hooks.slack.com/services/YOUR/SLACK/WEBHOOK"
  },
  {
    "type": "discord",
    "webhook_url": "https://discord.com/api/webhooks/YOUR/DISCORD/WEBHOOK"
  }
]
```

#### Notification Events

Notifications are sent for the following events:

- **Failover to Backup IP**: When a health check fails and the system switches to a backup IP
- **Failover to Priority IP**: When switching from a backup IP to a priority IP
- **Recovery (Return to Priority)**: When a priority IP becomes healthy again and the system returns to it
- **Failover within a Priority Level**: When one IP fails but another IP at the same priority remains healthy
- **Recovery within a Priority Level**: When an IP at the current priority level becomes healthy again

For CNAME origins, the event labels use `Target` instead of `IP`.

Each notification includes:

- Origin name and zone
- Record type (A, AAAA, or CNAME)
- Old and new IP address(es) for A/AAAA, or DNS targets for CNAME
- Event type
- Reason for the failover
- Timestamp

For CNAME origins, Slack and Discord show `Old Target` and `New Target`
with each candidate's `cname_targets[].name`, priority, and DNS destination.
For example, a switch from `primary` at priority 100 to `backup` at priority 0
shows:

```text
Old Target: primary (priority 100)
            primary.example.net
New Target: backup (priority 0)
            backup.example.net
```

Use descriptive candidate names, including Tunnel names when the destinations
are Cloudflare Tunnel UUID hostnames. These labels come from the configuration;
no Cloudflare Tunnel API lookup or additional API permissions are required.
If the previous DNS destination is not a configured candidate, its hostname is
shown without a candidate label. See [CNAME failover](docs/cname-failover.md)
for a complete configuration example.

Both notification services include failed health checks when available, with
the priority, IP address or named CNAME target, and check error (including the
HTTP status for an unhealthy HTTP response). Discord also shows the hostname
of the machine running the health check. In a container, this is the container
hostname; configure it if you want the underlying host name to appear.

## Usage

The application accepts both JSON and YAML configuration files. The file format is automatically detected based on the file extension (`.json`, `.yaml`, or `.yml`).

**Using JSON configuration:**
```bash
./gslb -config config.json
```

**Using YAML configuration:**
```bash
./gslb -config config.yaml
```

You can also specify an alternative configuration file path:

```bash
./gslb -config /path/to/your/config.json
# or
./gslb -config /path/to/your/config.yaml
```

**Using a directory path:**

If you provide a directory path, the application will automatically search for configuration files in this order:
1. `config.yaml`
2. `config.yml`
3. `config.json`

```bash
./gslb -config /path/to/config/directory
```

### One-shot Mode

One-shot mode performs health checks and necessary failovers once without running continuously:

```bash
./cloudflare-gslb-oneshot -config config.json
# or with YAML
./cloudflare-gslb-oneshot -config config.yaml
```

This is useful for:
- Running health checks via cron jobs
- Batch processing in CI/CD pipelines
- Kubernetes CronJobs
- Testing configuration

### Web UI for maintenance

Set `shared_priorities: true` at the top level of your YAML configuration
(`"shared_priorities": true` in JSON). Set `GSLB_POSTGRES_DSN` in the daemon
and every oneshot job that manages the same records. Use the same PostgreSQL
database and schema, and the same record and candidate configuration, for
all instances. Create the database and its target schema first. On startup,
the application creates or migrates `gslb_priority_overrides` and creates
`gslb_withdrawn_cnames` when needed. The database role needs permission to
create and migrate the tables and to select, insert, and update their rows. Use a connection string such as
`postgres://gslb@db.example.net/gslb?sslmode=verify-full&connect_timeout=5`,
providing any credentials through your deployment's secret store.

Start the daemon with the Web UI:

```bash
./gslb -config config.yaml -web-listen 127.0.0.1:8080
```

Open `http://127.0.0.1:8080`. Without OAuth, the UI allows only local access.
If a scheduler already runs oneshot, run the UI by itself:

```bash
./gslb -config config.yaml -web-listen 127.0.0.1:8080 -web-only
./cloudflare-gslb-oneshot -config config.yaml
```

Use the up and down buttons to reorder A and AAAA groups or CNAME candidates,
then save. The next health check uses the saved order and selects the first
healthy group even if `return_to_priority` is false. Each IP group retains
its round robin behavior. Resetting restores the configuration file's order
and `return_to_priority` behavior. With `return_to_priority: false`, a
healthy current group may stay selected after a reset. To move traffic
back first, put the desired group at the top, save, and let a check switch DNS
before resetting.

Use **一時停止** next to an individual IP address or CNAME destination to
exclude it from selection, and **再開** to make it eligible again. Pausing
takes effect when the next DNS check reconciles the record. If no healthy
replacement is available, the check withdraws the paused value anyway. This
can leave the name without a record of that type until a healthy candidate
becomes eligible. Cached DNS answers and existing connections can still be
used by clients. Pauses survive priority resets and process restarts.
Once GSLB attempts to withdraw a CNAME for maintenance, it retains permission
to recreate that record if it disappears while still configured. That covers
a Cloudflare deletion that takes effect after the candidate has resumed.
Upgrade all daemon and oneshot instances that manage these records before
using pauses.

PostgreSQL serializes saves and checks for the same record. With shared
priorities enabled, a check verifies its database transaction before each
Cloudflare write and cancels its requests when it detects a lost transaction.
Cloudflare may already have accepted a request that was in flight when the
transaction was lost; the next check reconciles its result. PostgreSQL can
also commit a change before its response times out. If the UI reports that a
save could not be confirmed, reload the page to see the stored state.

If a saved order no longer matches the configured groups, reset the order in
the UI. With no paused targets, health checks and failover for that record
stop until the order is reset. If targets are paused, checks continue with
the configured order and keep those targets excluded.

#### Optional GitHub OAuth

Register a GitHub OAuth App with the Web UI URL as its homepage and
`https://gslb.example.net/auth/github/callback` as its authorization
callback URL. Set these variables on the web process:

- `GSLB_GITHUB_CLIENT_ID`
- `GSLB_GITHUB_CLIENT_SECRET`
- `GSLB_GITHUB_CALLBACK_URL` with the exact registered callback URL
- `GSLB_GITHUB_ALLOWED_IDS` with comma-separated numeric GitHub account IDs
  (for example, use `gh api user --jq .id` to find your own ID)

For remote use, serve the UI through an HTTPS reverse proxy that preserves
the public Host header. A local OAuth callback can use HTTP on a loopback
address. The application uses GitHub only to verify the operator's identity
and keeps its own eight-hour session cookie.

### Docker Usage

The application is available as Docker images for both continuous and one-shot modes:

#### Continuous Mode

```bash
# With JSON configuration
docker run -v /path/to/your/config.json:/app/config/config.json ghcr.io/bootjp/cloudflare-gslb:main

# With YAML configuration
docker run -v /path/to/your/config.yaml:/app/config/config.yaml ghcr.io/bootjp/cloudflare-gslb:main
```

#### One-shot Mode

```bash
# With JSON configuration
docker run -v /path/to/your/config.json:/app/config/config.json ghcr.io/bootjp/cloudflare-gslb-oneshot:main

# With YAML configuration
docker run -v /path/to/your/config.yaml:/app/config/config.yaml ghcr.io/bootjp/cloudflare-gslb-oneshot:main
```

Both images support multiple architectures (amd64/x86_64 and arm64) automatically.

## Testing

To run tests, use the following command:

```bash
go test ./...
```

For detailed output, add the `-v` option:

```bash
go test ./... -v
```

To generate a coverage report:

```bash
go test ./... -coverprofile=coverage.out
go tool cover -html=coverage.out
```

## Important Notes

- This tool requires a Cloudflare API token with appropriate permissions (DNS editing permissions).
- ICMP health checks may require privileges (often root permissions on many systems).
- When the proxy feature is enabled, IP addresses will route through Cloudflare's network, which may restrict certain protocols or configurations.
- It is recommended to test in a testing environment before using in a production environment.
- Even if you have Cloudflare's proxy flag turned off, configuring a failover IP list enables flexible and reliable failover.

## Limitations of Cloudflare DNS Round Robin

While Cloudflare advertises DNS Round Robin as a "zero-downtime" solution, it's important to note a significant limitation: **when using Cloudflare Proxy (orange cloud), DNS Round Robin does not properly failover in case of server failures**.

When a server fails behind Cloudflare Proxy:
1. The DNS Round Robin continues to include the failed server's IP in rotation
2. Cloudflare's proxy attempts to connect to the failed server
3. Users experience connection failures or timeouts when their requests are routed to the failed server

This occurs because the proxy layer masks the actual server failures from the DNS layer. To achieve true zero-downtime with Cloudflare services, consider using:
- This GSLB solution, which actively monitors servers and updates DNS records
- Cloudflare Load Balancers (a paid service that properly handles failover)
- Server-side health checks with proper error handling

If you must use DNS Round Robin with proxied records, implement additional client-side retry logic to handle potential failures. 
