# bootme

Netboot hosts with DHCP, TFTP and HTTP from one binary. By default your existing
DHCP server keeps leasing addresses and bootme only adds the boot information
(proxyDHCP). It can instead [be the DHCP server](#authoritative-dhcp).

Supports x86 BIOS, x86_64 UEFI and ARM64 UEFI, normally by chainloading iPXE.

## Quick start

```sh
go install github.com/the-maldridge/bootme/cmd/bootme@latest   # or: go build ./cmd/bootme

# bootme does not ship iPXE; fetch it (or build your own).
mkdir -p /srv/bootme && cd /srv/bootme
curl -fLO https://boot.ipxe.org/undionly.kpxe
curl -fL -o ipxe.efi https://boot.ipxe.org/x86_64-efi/ipxe.efi
curl -fL -o ipxe-arm64.efi https://boot.ipxe.org/arm64-efi/ipxe.efi
# then put your kernels, initrds and install media here too
```

`/etc/bootme/config.yaml`:

```yaml
interface: eth0
data_dir: /srv/bootme
profiles:
  alpine:
    kernel: alpine/vmlinuz
    initrd: [alpine/initramfs]
    cmdline: "console=tty0 alpine_repo={{.HTTPBase}}/files/alpine/apks"
backends:
  - type: static
    hosts:
      - { mac: "52:54:00:12:34:56", profile: alpine }
```

```sh
bootme render -mac 52:54:00:12:34:56   # see what that host would get
bootme                                 # serve
```

## How a host boots

In proxy mode:

1. Firmware broadcasts a DHCP DISCOVER. Your DHCP server offers an address;
   bootme offers the iPXE loader for the host's architecture.
2. The firmware fetches the loader over TFTP.
3. iPXE does DHCP again. bootme answers with `http://<bootme>:8080/ipxe/<mac>`.
4. iPXE runs that script and fetches everything else over HTTP.

Firmware that is already iPXE (common in virtual machines) starts at step 3.
Hosts that no backend matches get no reply from bootme.

TFTP is slow for large files, so keep it to the loader.

## Configuration

| Key | Default | Meaning |
|---|---|---|
| `interface` | required | where to listen for DHCP |
| `data_dir` | required | served over TFTP and HTTP |
| `address` | interface's first IPv4 | address advertised to clients |
| `mode` | `proxy` | or `authoritative` |
| `dhcp` | | settings for [authoritative mode](#authoritative-dhcp) |
| `loaders` | see above | per-arch loader file, e.g. `{ efi-x86_64: snponly.efi }` |
| `lookup_timeout` | `2s` | how long backends have to answer |
| `http.listen` | `:8080` | |
| `tftp.listen` | `:69` | |
| `profiles` | none | named boot targets, see below |
| `backends` | required | asked in order |

Architectures are `bios`, `efi-x86_64` and `efi-arm64`. `-debug` also logs
clients that were ignored.

## Authoritative DHCP

bootme can be the DHCP server for the subnet its interface is on. It hands out
only the addresses your backends name: there are no dynamic pools, and relayed
requests are not supported.

```yaml
interface: eth0
mode: authoritative
data_dir: /srv/bootme
dhcp:
  lease_time: 12h            # default
  router: 10.0.0.1
  dns: [10.0.0.2]
  domain: lab.example
  domain_search: [lab.example]
  ntp: [10.0.0.3]
backends:
  - type: static
    hosts:
      - { mac: "52:54:00:12:34:56", address: 10.0.0.10/24, hostname: n1, profile: alpine }
      - { mac: "52:54:00:12:34:57", address: 10.0.0.11/24 }   # address only
```

Every DHCP client is looked up, netbooting or not. A backend gives an address as
a `lease`, next to or instead of the boot fields:

```json
{"profile": "alpine", "lease": {"address": "10.0.0.10/24", "hostname": "n1"}}
```

`router` and `dns` in a lease override the `dhcp` settings. The address must be
in the server's own subnet, with the same prefix length.

- Match leases on the MAC. A running system sends no UUID, and no `arch`.
- Give a host the same lease whatever `arch` and `ipxe` are.
- The first backend that answers supplies both the lease and what to boot. A
  static `default` has no address, so it does nothing for unknown hosts here.
- A host with no lease, or whose lookup fails, gets **no reply**. bootme never
  refuses such a host its address, so a broken backend cannot take addresses
  away; a host you remove keeps its address until the lease runs out. A host
  asking for an address other than its own is refused.
- Backends are asked on every renewal. If one is down for longer than leases
  last, hosts lose their addresses.

Check what a host would get, netbooting or not:

```sh
bootme render -mac 52:54:00:12:34:56
bootme render -mac 52:54:00:12:34:56 -arch none
```

### Redundant servers

Run two or more bootme servers whose backends give the same answers. They share
no state. Set a delay on all but the first:

```yaml
dhcp:
  reply_delay: 5s
```

A delayed server drops its reply when it sees the client choose another server.
It cannot see another server answer a rebooting or rebinding client, so it
sends a duplicate after the delay, which clients ignore.

## What a host boots

A profile, and every backend answer, uses these fields. Set exactly one of
`kernel`, `script` or `bootfile`.

| Field | Meaning |
|---|---|
| `kernel` | URL, or path in `data_dir`; bootme writes the iPXE script |
| `initrd` | list, with `kernel` |
| `cmdline` | kernel arguments, with `kernel` |
| `script` | your own iPXE script, for menus and the like |
| `bootfile` | offer this file as is, without iPXE |

`cmdline` and `script` may use `{{.HTTPBase}}`, `{{.MAC}}` and `{{.Arch}}`.
Files in `data_dir` are at `{{.HTTPBase}}/files/...`.

For UEFI hosts with an initrd, bootme adds `initrd=initrd.magic` to the kernel
command line unless `cmdline` already has `initrd=`.

## Profiles

Profiles are named boot targets in the top-level `profiles` key. A backend can
answer with just `profile: <name>` instead of the fields above, which keeps
paths next to the files they point to. A profile can vary by architecture:

```yaml
profiles:
  alpine:
    kernel: alpine/x86_64/vmlinuz
    initrd: [alpine/x86_64/initramfs]
    arch:
      efi-arm64:
        kernel: alpine/aarch64/vmlinuz
        initrd: [alpine/aarch64/initramfs]
```

A backend that names a missing profile, or one with nothing for the host's
architecture, is an error: the host gets no reply.

## Backends

A backend with no answer for a host passes it to the next one. A backend that
**fails** stops the lookup, and the host gets no reply, so that an outage never
boots a machine into a fallback image.

### static

Maps hosts (by `mac` or `uuid`) to profiles, with an optional `default` profile
for unknown hosts. In authoritative mode hosts also take an `address` and
`hostname`, and may leave out `profile`.

```yaml
- type: static
  hosts:
    - { mac: "52:54:00:12:34:56", profile: alpine }
  default: rescue
```

Take UUIDs from bootme's log; their byte order can differ from `dmidecode`.

### http

```yaml
- type: http
  url: https://inventory.internal/boot
  headers:                                   # optional
    Authorization: "Token ${BOOT_TOKEN}"
```

`${NAME}` in a header value is replaced from the environment, which keeps
secrets out of the file. bootme refuses to start if the variable is unset.

bootme POSTs the request as JSON. Reply `200` with `{"profile": "<name>"}` or
the fields above, or `404` for no match. Note that a mistyped URL also tends to return 404.

### exec

```yaml
- type: exec
  command: bootme-plugin-inventory   # found on PATH
  args: []
  config: { site: lab }              # passed to the plugin as JSON
```

Go plugins implement `plugin.Backend` and call `plugin.Serve`; see
[examples/bootme-plugin-example](examples/bootme-plugin-example/main.go).

Other languages speak the protocol directly: one JSON object per line, requests
on stdin, replies on stdout, logs on stderr.

```
<- {"type":"init","version":1,"config":{"site":"lab"},"http_base":"http://10.0.0.5:8080"}
-> {"type":"ready"}
<- {"type":"lookup","id":1,"request":{"mac":"52:54:00:12:34:56","arch":"efi-x86_64","ipxe":false}}
-> {"id":1,"decision":{"kernel":"alpine/vmlinuz"}}
```

(`<-` is read by the plugin, `->` is written by it.)

- Reply to a lookup with its `id` and one of `decision`, `"no_match":true` or
  `"error":"..."`. Replies may be in any order.
- Reply to `init` with `{"error":"..."}` to refuse to start.
- Flush stdout after each line, and exit when stdin closes.
- A plugin that exits or writes anything else to stdout is restarted.

The request fields are in [plugin/types.go](plugin/types.go). Answer the same
way whether `ipxe` is true or false; bootme handles the stages.

## Running it

- Needs permission to bind UDP 67, 69 and (in proxy mode) 4011, e.g. root or
  `setcap cap_net_bind_service=+ep bootme`.
- In proxy mode, do not run it on the same host as the DHCP server. In
  authoritative mode, make sure no other DHCP server is running on the host;
  both may be able to bind port 67 without an error.
- TFTP transfers use ephemeral UDP ports, which firewalls must allow.
- HTTP has no authentication or TLS. Keep it on the provisioning network and
  keep secrets out of `data_dir`. Symlinks leaving `data_dir` are not followed.
- In proxy mode behind a DHCP relay, add bootme as a second relay target.
- Configuration is read at startup only.

## Not supported

Dynamic address pools, authoritative DHCP through a relay, DHCPv6, UEFI HTTP
Boot, 32-bit UEFI, Raspberry Pi native netboot and Secure Boot.
