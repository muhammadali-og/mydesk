# mydesk-server

Rendezvous (ID registry + presence) and relay server for MyDesk. One Go binary, also serves the web client. Wire protocol: `docs/PROTOCOL_V2.md` section A.

## Build

```
go build -o mydesk-server .          # Windows: mydesk-server.exe
```
The build embeds `web/`; copy `clientweb/` into `server/web/` first, or run with `-web <dir>`.
Cross-compile for a Linux VPS: `GOOS=linux GOARCH=amd64 go build -o mydesk-server .`

## Run

```
./mydesk-server -addr :8080 -data ./data -key "my-secret"
```

| Flag | Default | Meaning |
|---|---|---|
| `-addr` | `:8080` | Listen address (plain HTTP). |
| `-data` | `./data` | Holds `devices.json` (IDs and public keys) and `certs/`. Back it up: it is the ID registry. |
| `-key` | `""` | Server key hosts must present to register (env `MYDESK_SERVER_KEY`). Empty means open registration. |
| `-web` | `""` | Serve the web client from this directory instead of the embedded copy. |
| `-domain` | `""` | Let's Encrypt TLS on :443 plus redirect on :80 (certs cached in `<data>/certs`). |
| `-trust-proxy` | `false` | Trust `CF-Connecting-IP` / rightmost `X-Forwarded-For` from any peer. Loopback peers are always trusted. |

Ctrl+C shuts down gracefully.

### Limits

* Rate limits per client IP (IPv6 by /64): `/api/connect` 30/min, `/api/presence` 60/min, `/host` 20/min, `/relay` 60/min.
* Concurrent paired relays: 500 total, 20 per client IP. Pending sessions: 1000 total, 10 per host ID. `/api/connect` returns 503 (relays) or 429 (pending) when exceeded.
* Registered devices: max 50,000 (new registrations get a `server full` error); devices unseen for 180 days are pruned at startup. `lastSeen` is persisted at most once per 10 minutes per device (and on shutdown); new devices and name changes save immediately.
* Relay messages are limited to 8 MiB each.

Client IP: `CF-Connecting-IP` (if present), else the rightmost `X-Forwarded-For` entry, is used only when the TCP peer is loopback or `-trust-proxy` is set; otherwise the TCP peer address is used.

## Deploy on a VPS (systemd)

```
sudo useradd -r -s /usr/sbin/nologin mydesk
sudo install -d -o mydesk /opt/mydesk /var/lib/mydesk
sudo install mydesk-server /opt/mydesk/
```

`/etc/systemd/system/mydesk-server.service`:
```
[Unit]
Description=MyDesk server
After=network-online.target

[Service]
User=mydesk
Environment=MYDESK_SERVER_KEY=change-me
ExecStart=/opt/mydesk/mydesk-server -domain desk.example.com -data /var/lib/mydesk
AmbientCapabilities=CAP_NET_BIND_SERVICE
Restart=always

[Install]
WantedBy=multi-user.target
```
`sudo systemctl enable --now mydesk-server`. Point the DNS A record at the VPS first (Let's Encrypt needs :80 and :443 reachable).
Without a domain, drop `-domain`, use `-addr :8080` and put your own TLS proxy in front.

## Behind a Cloudflare named tunnel

Run the server on loopback and let `cloudflared` publish it:
```
./mydesk-server -addr 127.0.0.1:8080 -key "my-secret"
cloudflared tunnel run --url http://127.0.0.1:8080 <tunnel-name>
```
The peer is loopback, so the real client IP is taken from `CF-Connecting-IP`. Use `-trust-proxy` only if the server is reached through a non-loopback proxy that you control. WebSockets work through the tunnel; the server pings relay sockets every 20 s to keep them open.

## Firewall

* Direct TLS (`-domain`): open TCP 80 and 443.
* Plain `-addr :8080`: open TCP 8080 (or whatever you chose).
* Cloudflare tunnel: no inbound ports; it connects outbound only.
