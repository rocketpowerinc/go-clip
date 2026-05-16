# go-clip

Tiny encrypted clipboard sync for one Windows desktop and one Linux desktop.

`go-clip` is intentionally small: it syncs UTF-8 text clipboard contents over a TCP connection using a shared token and AES-GCM. It is best used over a private LAN or Tailscale.

## Downloads

Grab the latest release asset for your OS:

- `go-clip-windows-amd64.exe`
- `go-clip-linux-amd64`

## Linux dependency

On Ubuntu, install clipboard command-line helpers:

```bash
sudo apt update
sudo apt install -y wl-clipboard xclip xsel
```

Wayland uses `wl-copy` / `wl-paste`; X11 falls back to `xclip` or `xsel`.

## Quick Start

Pick a long shared token. Use the same token on both computers.

On the computer that will listen:

```bash
GOCLIP_TOKEN="change-this-long-random-secret" ./go-clip-linux-amd64 --listen :8377
```

On Windows PowerShell, connecting to that listener:

```powershell
$env:GOCLIP_TOKEN="change-this-long-random-secret"
.\go-clip-windows-amd64.exe --connect 100.101.102.103:8377
```

Replace `100.101.102.103` with the listener's real LAN or Tailscale IP. The `100.x.y.z`
text in examples is only a placeholder; do not run it literally.

You can also run Windows as the listener:

```powershell
$env:GOCLIP_TOKEN="change-this-long-random-secret"
.\go-clip-windows-amd64.exe --listen :8377
```

And Ubuntu as the connector:

```bash
GOCLIP_TOKEN="change-this-long-random-secret" ./go-clip-linux-amd64 --connect 100.101.102.103:8377
```

To find the listener address:

- Tailscale: use `tailscale ip -4` on the listener machine, or copy the machine's IPv4
  address from the Tailscale admin/device UI.
- LAN: use the IPv4 address for the active network adapter on the listener machine.
- If Linux logs `lookup 100.x.y.z ... no such host`, the connector is still using the
  placeholder instead of a real IP address.

## Flags

```text
--listen :8377             Listen for peers.
--connect host:8377        Connect to a peer.
--token secret             Shared token. GOCLIP_TOKEN is preferred.
--interval 700ms           Clipboard polling interval.
--max-bytes 262144         Maximum text clipboard payload size.
--verbose                  Print sync events.
--version                  Print version.
```

## Build

```bash
go test ./...
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o dist/go-clip-windows-amd64.exe .
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o dist/go-clip-linux-amd64 .
```

## Notes

- Text clipboard only for now.
- Use Tailscale if you do not want to think about firewalls or port forwarding.
- Do not expose the listener to the public internet.
