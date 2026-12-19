# Troubleshooting

*🇬🇧 English · [🇩🇪 Deutsch](../de/troubleshooting.md)*

Most problems come down to one of: the Relay isn't running, the phone and the
Relay aren't on the same network, or the app's saved trust for the Relay is
stale. Start with the logs.

## Look at the logs

```bash
systemctl status poolpilot-relay        # up? failed? since when?
journalctl -u poolpilot-relay -f        # live logs; Ctrl-C to stop
journalctl -u poolpilot-relay -b        # everything since the last boot
```

Thanks to the installer, these logs survive reboots. The self‑update helper
logs separately:

```bash
journalctl -u poolpilot-relay-updater
```

## Repeated mDNS RFC6762 log lines

If you see lines like this repeat on every start:

```
INFO … mdns.go:475: dnssd: In both multicast query and multicast response messages, the Recursion Available bit MUST be zero on transmission. (RFC6762 18.7)
```

that's **normal and harmless** — nothing is broken. They come from the discovery
library the Relay uses to advertise itself over mDNS: before sending each packet
it clears a header flag that RFC 6762 requires to be zero and logs a note. The
packet that actually goes out is correct, and discovery works.

The same goes for bursts of this line, often several at once (on Home Assistant
typically while a backup runs or apps restart):

```
INFO … netlink_linux.go:29: route ip+net: no such network interface
```

The library watches network interfaces come and go; when a short-lived virtual
interface is already gone by the time it looks, it logs this and skips it.

Newer Relays suppress both by default; if you want them back (to debug
discovery), set `MDNS_VERBOSE_LOGS=1` in the config, or enable **Additional mDNS
logs** on the Home Assistant app's Configuration tab.

## The app can't reach the Relay

1. **Is it running?** `systemctl status poolpilot-relay` should show
   `active (running)`. If not, `sudo systemctl restart poolpilot-relay` and check
   the logs.
2. **Same network?** At home the app finds the Relay over your LAN. Make sure the
   phone is on the same Wi‑Fi (not on guest Wi‑Fi or mobile data).
3. **No status after a factory reset?** A factory reset gives the Relay a
   brand‑new identity, which no longer matches what your app remembered — so
   the app gets no status from the Relay any more, even though it's fine. The
   **PoolPilot Relay** page in the app then shows
   "Status unavailable" (iOS) or
   "Couldn't reach the relay for a status update." (Android).
   Away from home, the app can't reach your pool through the Relay either.
   Fix it by **removing the Relay in the app and pairing it again** (see below).

## Remote access paused, or the Relay forgot its household

If the Relay's remote tunnel can't connect for a couple of minutes, the Relay
asks the PoolPilot cloud why, and acts on the answer. It does the same while
it has no end-to-end remote address it can serve (the cloud hasn't delivered
one yet, or end-to-end access is switched off): a few times in the first hour
after a start, then about once an hour. Remote access isn't available then,
and the log line says *"no end-to-end proxy to serve yet"*. That needs no
action. One
`relay lifecycle:` line in the log marks each change:

- **"parking the tunnel; credentials kept" (`state=suspended`)**: the
  household's subscription isn't active (for example it lapsed). The Relay
  stops trying to connect remotely but keeps everything else. It checks again
  periodically, and right away whenever you open the app at home, and it
  resumes by itself once the subscription is active again. `GET /v1/status`
  shows the reason in `tunnel.last_error` (e.g. `suspended: lapsed`).
- **`state=unknown`**: the cloud didn't recognise this Relay several times
  over a few hours. The Relay pauses remote access the same way, keeps its
  settings and keeps checking. If it doesn't clear up, the cloud most likely
  no longer knows this Relay: either the household behind it no longer
  exists (e.g. it was deleted before the cloud could tell Relays, or more
  than about 90 days before the Relay came back), or the Relay itself was
  deleted (see the next point) and only came back more than about 90 days
  later. Pairing again won't work while the old phones are still paired to
  it, so do a [factory reset](#factory-reset) and then set the Relay up again
  from the app.
- **"control plane reports the relay deleted; dropped household data"**: the
  PoolPilot cloud no longer knows this Relay. Either the household was
  deleted (e.g. via "Delete all my data" in the app), or only the Relay was
  deleted, because it was removed in the app and then had no contact for
  30 days, because PoolPilot removed it (at once, or after 30 days without
  contact), or because it had no contact for 12 months. The line's
  `reason=` says which: `household_deleted` or `relay_deleted`. The
  Relay forgets everything that belonged to its household (paired phones,
  controllers, cloud credentials) and is ready to be set up again. It keeps
  its own identity, so its pairing QR code and fingerprint stay the same.
  Just set it up again from the app (below). To get a fresh identity (e.g.
  before giving the device away), use a [factory reset](#factory-reset).
  Relays up to v1.1.0 write this line as "household deleted in the cloud;
  dropped household data" for either cause, with an empty `reason=` when
  only the Relay was deleted.
- **"household reset over the LAN API; dropped household data"**: the same
  reset, done right away. When you use "Delete all my data" in the app while
  your phone is on the same network as the Relay, the app asks the Relay to
  forget the household immediately (`POST /v1/household-reset`, LAN only)
  instead of waiting for the Relay to notice on its own. The outcome is
  identical to the line above: the identity is kept, and the Relay is ready
  to be set up again. If the phone can't reach the Relay at that moment,
  nothing is lost — the Relay still notices by itself, after a few minutes
  with a controller set up, or within about a day without one.

## Re-pair the Relay

Show the pairing code on the device and pair from the app:

```bash
sudo poolpilot-relay show-pairing
```

Scan the QR code with the PoolPilot app or your phone's camera, open the
printed link on your phone, or type the fingerprint into the app's manual
entry. This is read‑only and safe to run any time.

## Owner and member phones

Every phone paired with the Relay has a role on the Relay, set when it pairs:

- **Owner**: the phone that set the Relay up, and a phone that took the owner
  role back with a [recovery code](#lost-owner-access).
- **Member**: a phone that joined with an invite from the owner.

Both see the pool, its readings, alerts and the controller's own web interface,
and both can remove **themselves** from the Relay. Changing the Relay itself is
for owners only: adding, changing or removing controllers, regenerating a
controller's remote link, changing alert rules, removing **another** phone,
installing updates or switching automatic updates, and the household and factory
resets. A member phone that asks for one of these gets `403` with the error code
`owner_required` from the Relay's local API, and nothing changes. One thing any
phone can cause: if it is the **last** phone paired with the Relay and removes
itself, the Relay resets itself like a factory reset (see
[Factory reset](#factory-reset)).

No other phone can remove the **last** owner phone. A member phone that tries
gets `403` with `owner_required` (see above). If two owner phones try to remove
each other at the same moment, the second request gets `409` with the error
code `last_owner_device`. In both cases nothing changes. The last owner phone
can still remove itself. If it is lost, take the owner role back with a
[recovery code](#lost-owner-access) first, then remove the lost phone.

A removed phone loses access to the Relay at once. The Relay also reports the
removal to the PoolPilot cloud. If the cloud cannot be reached at that moment,
the Relay keeps the report and keeps retrying on its regular check-ins until
the cloud confirms it, for up to 30 days. This does not need an active
subscription. Only while remote access is
[paused](#remote-access-paused-or-the-relay-forgot-its-household) as
`suspended: revoked` (PoolPilot has blocked the household) or `unknown` does
the Relay hold the report. It sends it once the pause ends, within the same 30
days.

Operating the pool stays with every household phone: members can use the
controller's own web interface, including the settings it offers. The owner-only
list above covers the Relay's own household-wide configuration, not the
controller's settings.

Phones paired before the Relay stored roles get theirs assigned once, when the
Relay first starts with this version: the phone that set the Relay up, and any
phone whose origin the Relay cannot tell for certain, become owners; a phone
that clearly joined later through an invite becomes a member. If a phone ends up
with the wrong role, an owner can remove it and invite it again, or take the
owner role back with a recovery code (below).

The role on the Relay is set at pairing and cannot be changed afterwards, not in
the app either. To give a member phone owner rights, first disconnect it from
the Relay in the app, then pair it again with a
[recovery code](#lost-owner-access). That also makes it an owner in the
household, so it can, for example, invite others and remove them. An invited
phone is always a member on the Relay.

Take care if it is the last phone paired with the Relay: disconnecting it at
home makes the Relay reset itself (see [Factory reset](#factory-reset)), and a
recovery code no longer applies afterwards.

## The household is at its device limit

A household can have your own device plus up to 10 more signed in at once. When
it is full, the Relay refuses to pair another phone that joins with an invite.
Taking the owner role back with a recovery code is the one exception: it is
admitted even when the household is full, up to one device over the limit, so
an owner who lost every phone can get back in and then remove the stale ones. A
second recovery while the household is already one over the limit is refused
until a phone is removed. The app is told a full household with `409` and the
error code `household_device_quota` (or `device_quota` when it is this Relay's
own list that is full). Nothing is paired and nothing is used up: the invite or
recovery code keeps working until it expires.
The limit is checked before the invite code itself, so a mistyped or expired
invite gets this answer too and is only refused for what it is once there is
room. A rare exception: if two phones pair at the same moment for the last
free place, on this Relay's own list or in the household, the one that loses
can find its code used up and then needs a new one.

To make room, an owner removes a phone that is no longer used under
**PoolPilot Relay → Paired devices** in the app, or a member signs out on a
phone they no longer need. Then pair again: with the same code while it is
still valid, otherwise with a new code of the same kind (a new invite from an
owner, or a fresh recovery code from [`show-recovery`](#lost-owner-access)).

A phone that is already in the household (it is paired with another Relay of
the same household) does not need a free slot in the household to pair this
Relay too: it keeps its place in the household and takes no extra one. This
Relay's own device list still needs room, though (`device_quota`). The app sends a short-lived
proof of that with the pairing, and the Relay passes it on to the PoolPilot
cloud without reading or storing it. This needs Relay v1.1.0 or later, a
cloud and an app that support it; with an older Relay or app, a full household
refuses that phone as well. A phone that belongs to several households tries
them one after the other with the same code.

If you are taking the owner role back because no owner phone is left, a
full household no longer stops you: recover with the code, then remove the
phones that are gone under **PoolPilot Relay → Paired devices**. This needs a
Relay and a PoolPilot cloud that both include that exemption. On Relays up to
v1.0.0 the Relay itself still refuses with `409 device_quota`; and with a newer
Relay but a cloud that does not have the exemption yet, the cloud answers
`409 household_device_quota`. In both cases nothing is paired and the recovery
code is not used up, so a member has to sign out on a phone they no longer need
first; if that takes longer than the code lasts, get a fresh one with
`show-recovery`. If no member can (the extra phones were reset or uninstalled
without signing out), see [Still stuck?](#still-stuck).

Relays up to v0.12.0 answer this case with `409 voucher_quota` instead, for which
the app says to wait a few minutes and try again with the same code. Waiting
does not help there either: make room first.

## Lost owner access

If no phone can act as the household owner any more, mint a one‑time recovery
code on the device and scan it with the phone that should become the owner:

```bash
sudo poolpilot-relay show-recovery
```

The code expires after a few minutes and is single‑use. It only works on a Relay
that has been paired before and is still set up. A Relay whose last phone removed
itself has reset itself (see [Factory reset](#factory-reset)); set it up again
with [`show-pairing`](#re-pair-the-relay) instead. See
[Commands](commands.md#poolpilot-relay-show-recovery).

## A stuck or failed update

Self‑update rolls back on its own if a new version doesn't come up healthy, so
your Relay keeps running the version it had. To see what happened:

```bash
journalctl -u poolpilot-relay-updater   # reject / rollback reasons live here
```

To force a clean reinstall of the current release, re‑run the installer — it's
idempotent:

```bash
curl -fsSL https://get.poolpilot.eu/install.sh | bash
```

## Factory reset

You can factory‑reset a Relay from the PoolPilot app — **only from the owner's
phone, and only at home on the same network as the Relay**. The Relay refuses a
factory reset through the remote tunnel, and from a member phone. This wipes its
pairing and identity and the agent restarts with a fresh one (systemd brings it
straight back up). Afterwards the Relay is unpaired —
[re‑pair](#re-pair-the-relay) it as if it were new. Because the identity
changed, remove the old Relay entry in the app first if it's still listed.
The one other way a Relay resets is when its last phone leaves (below).

**When the last phone leaves, the Relay resets itself.** If the last phone
paired with the Relay removes itself at home, on the same network (for example
the owner disconnecting their own phone when no other phone is paired), the
Relay does exactly what a factory reset does: it frees its place in your
household in the cloud, forgets its pairing, controllers and cloud credentials,
and restarts with a fresh identity, ready to be set up again right away. This
applies whatever the phone's role: a member phone that is the last one left
triggers it too, even though it can't start a factory reset itself. Afterwards
a [recovery code](#lost-owner-access) no longer applies; set the Relay up again
as new. The log shows *"relay reset: the last paired device left"*. This never
happens through the remote tunnel: the Relay refuses to remove its last phone
remotely.

After either reset the Relay needs a few seconds to restart. A setup attempted
in that moment is refused with `503` and the error code `resetting`, and nothing
is paired; try again once the Relay is back on the network.

## Update or reinstall

Re‑running the installer one‑liner updates a device to the current release and
repairs a broken install. It keeps your existing configuration and pairing:

```bash
curl -fsSL https://get.poolpilot.eu/install.sh | bash
```

## Remove the Relay

To uninstall completely:

```bash
# stop and disable the service (and the self-update watcher, if present)
sudo systemctl disable --now poolpilot-relay
sudo systemctl disable --now poolpilot-relay-updater.path 2>/dev/null || true

# remove the programs, systemd units, config and state
sudo rm -f /usr/local/bin/poolpilot-relay /usr/local/bin/poolpilot-relay-updater
sudo rm -f /etc/systemd/system/poolpilot-relay.service \
           /etc/systemd/system/poolpilot-relay-updater.service \
           /etc/systemd/system/poolpilot-relay-updater.path
sudo rm -rf /etc/poolpilot-relay /var/lib/poolpilot-relay /var/lib/poolpilot-relay-updater
sudo systemctl daemon-reload
```

The installer also made the systemd journal persistent. To undo that too
(optional):

```bash
sudo rm -f /etc/systemd/journald.conf.d/95-poolpilot-persistent.conf
sudo systemctl restart systemd-journald
```

## Still stuck?

Open an issue with your logs (redact anything sensitive):
<https://github.com/ylabonte/poolpilot-relay/issues>
