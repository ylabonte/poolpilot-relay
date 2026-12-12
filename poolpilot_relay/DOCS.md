# PoolPilot Relay

Run the PoolPilot edge agent as a Home Assistant app. It bridges your
**ProCon.IP**, **VIOLET** or **BADU Blue** pool controller to the PoolPilot
phone apps — at home over your Wi-Fi, and when you are away through the secure
tunnel to the PoolPilot cloud — so you do not need a separate Raspberry Pi for
it.

## Requirements

This app runs the **same agent** as a standalone PoolPilot Relay install, so the
same things apply:

- **PoolPilot Pro** (an active subscription) and the iOS or Android app. The
  Relay is paired to your household from the app; until it is paired it serves
  only an unauthenticated info endpoint (`/v1/info`) plus the LAN-only pairing
  endpoint — nothing else.
- A **ProCon.IP**, **VIOLET** or **BADU Blue** controller reachable on your
  local network.
- Home Assistant OS or Supervised (apps require the Supervisor) on a **64-bit**
  system (`aarch64` or `amd64`). 32-bit installs are not supported.

## Install

1. In Home Assistant, go to **Settings → Apps → App store**.
2. Open the **⋮** menu (top right) → **Repositories**, and add:
   `https://github.com/ylabonte/poolpilot-relay`
3. Find **PoolPilot Relay** in the store, open it, and click **Install**.
4. Start the app, then open the PoolPilot phone app and **pair** this Relay. The
   Relay announces itself on your LAN via mDNS, so the phone app discovers it
   automatically and walks you through pairing — this is the normal path; you do
   not need to touch the app's console.

> **Advanced / recovery.** The `poolpilot-relay show-pairing` and `show-recovery`
> commands print the pairing link and the owner-recovery code, but there is no
> shell in this image and Home Assistant has no "exec into app" button. If you
> ever need them, run them via `docker exec` from a host shell (e.g. the
> Advanced SSH & Web Terminal app with Protection mode off). The container
> name embeds this repository's id (`addon_<repo-id>_poolpilot_relay`), so match
> it by substring:
>
> ```sh
> docker exec "$(docker ps --filter name=poolpilot_relay --format '{{.Names}}')" \
>   /usr/local/bin/poolpilot-relay show-pairing
> ```

## Configuration

Two settings, on the app's **Configuration** tab:

- **`lan_port`** (default **8443**) — the port the Relay's pinned HTTPS pairing
  API binds on the host network. Change it only if another app already uses 8443
  (the log then shows `bind: address already in use`). **Set it before pairing.**
  A phone that pairs afterwards picks the advertised port up over mDNS
  automatically; an already-paired phone keeps the port it paired on and does not
  re-resolve it, so changing the port on an already-paired Relay drops the direct
  LAN path — the app falls back to the cloud tunnel until you re-pair. Re-pairing
  an already-paired Relay goes through recovery/invite, not a fresh pairing.
  Disconnect the phone from the Relay in the app first; then the household
  **owner** pairs with the one-time recovery code (`show-recovery`), other
  phones via a new **invite**.
- **Additional mDNS logs** (`mdns_verbose_logs`, default **off**) — the
  discovery library prints harmless RFC 6762 notices (e.g. *"…the Recursion
  Available bit MUST be zero on transmission (RFC6762 18.7)"*) on every
  announce, and *"route ip+net: no such network interface"* in bursts when
  short-lived network interfaces vanish during backups or app restarts; both are
  hidden by default so the log stays readable. Turn this on only to debug
  discovery, then the extra lines reappear.

Everything else is fixed: the app talks to the PoolPilot cloud at
`api.poolpilot.eu` and stores its identity on the app's own persistent volume.

## Data & backups

All state — your pairing, controller registration, and the Relay's TLS identity
— lives under the app's persistent `/data` volume:

- It survives **restarts and app updates** automatically.
- It is included in **Home Assistant backups**. Restoring a backup restores the
  pairing.
- **Uninstalling the app deletes `/data`.** Home Assistant removes an app's data
  volume when the app is uninstalled, so a reinstall comes back as a *new* Relay
  identity and every paired phone has to pair again. Take a backup first, or be
  ready to re-pair.

> The TLS identity in `/data` is the pin your paired phones trust. Losing it
> (uninstalling, or reinstalling without restoring a backup) leaves paired
> phones without a status from the Relay until they pair again — the app's
> **PoolPilot Relay** page then shows
> "Status unavailable" (iOS) or
> "Couldn't reach the relay for a status update." (Android).
> That is why this volume matters.

## Updating

Do **not** expect the Relay to update itself here — self-update is disabled on
purpose, because the Home Assistant Supervisor owns app updates. When a new Relay
release ships, the app store offers the new version like any other app.

## Networking

The app runs on the **host network** so it can discover itself via mDNS, reach
your controller on the LAN, and serve its pinned HTTPS pairing API to the phone
apps. By default it binds port **8443**; if another app already uses that port,
set a different **`lan_port`** on the Configuration tab (see above).

## Troubleshooting

- **App won't pair / phone can't find it** — confirm the app is *started*, that
  Home Assistant and your phone are on the same LAN, and that the app's port
  (default 8443) is free.
- **Log shows `bind: address already in use`** — another app already holds the
  port. Set a different **`lan_port`** on the Configuration tab and restart. If
  the Relay was **already paired**, mind the re-pairing note under
  **Configuration** above — your phones keep the port they paired on.
- **Logs** — open the app's **Log** tab, or watch it from the Supervisor.

Full Relay documentation: <https://github.com/ylabonte/poolpilot-relay>.
