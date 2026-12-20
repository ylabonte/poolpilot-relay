# Konfiguration

*[🇬🇧 English](../en/configuration.md) · 🇩🇪 Deutsch*

Das Relay wird über eine einzige Datei konfiguriert:

```
/etc/poolpilot-relay/config
```

Es ist eine einfache `KEY=value`-Datei (ein systemd-*EnvironmentFile*). Der
Installer schreibt eine sinnvolle Standardkonfiguration, und **die meisten müssen
sie nie anfassen** — die spannenden Einstellungen liegen in der PoolPilot-App.
Ändere sie nur, wenn du einen konkreten Grund hast.

Nach jeder Änderung den Dienst neu starten:

```bash
sudo systemctl restart poolpilot-relay
```

## Einstellungen, die du nutzen könntest

| Einstellung | Standard | Was sie bewirkt |
| --- | --- | --- |
| `CLOUD_BASE_URL` | `https://api.poolpilot.eu` | Die PoolPilot-Cloud, mit der das Relay spricht. Wird vom Installer geschrieben — lass sie so, außer der Support sagt etwas anderes. |
| `LAN_LISTEN` | `:8443` | Adresse/Port, unter dem das Relay die App über dein LAN bedient. Ändere den Port nur, wenn `8443` mit etwas anderem auf dem Gerät kollidiert. |
| `POLL_INTERVAL` | `60s` | Der **Standard** dafür, wie oft das Relay deine Steuerung ausliest (eine Go-Dauer, z. B. `30s`, `2m`). Kürzer heißt frischere Werte und etwas mehr Last. Ein in der App gesetzter Wert (siehe [Abfrageintervall](#abfrageintervall)) hat Vorrang. |
| `UPDATE_DISABLED` | *(nicht gesetzt)* | Auf `1` setzen, um das **automatische Selbst-Update auf diesem Gerät vollständig abzuschalten**. Siehe [Selbst-Update](self-update.md), was das bedeutet (und warum der Schalter in der App, sobald es ihn gibt, meist die bessere Wahl sein wird). |

Die Standardkonfiguration, die der Installer schreibt, sieht so aus:

```bash
# PoolPilot Relay agent configuration (systemd EnvironmentFile).
CLOUD_BASE_URL=https://api.poolpilot.eu
# LAN_LISTEN=:8443
# POLL_INTERVAL=60s
# Self-update runs automatically at night. To update right away, re-run the
# installer; set UPDATE_DISABLED=1 here to opt this device out entirely.
# UPDATE_DISABLED=1
```

Zeilen, die mit `#` beginnen, sind Kommentare (inaktiv). Um eine zu aktivieren,
entferne das `#` und setze den Wert.

Eine Konfiguration von einem älteren Installer kann noch
`# TUNNEL_LISTEN=127.0.0.1:8480` enthalten. Das Relay liest `TUNNEL_LISTEN` nicht
mehr, die Zeile bewirkt also nichts, mit oder ohne `#`; du kannst sie löschen.

## Abfrageintervall

Der Eigentümer des Haushalts kann direkt in der PoolPilot-App
(**Einstellungen → PoolPilot Relay**) festlegen, wie oft das Relay die Steuerung
ausliest — zwischen **3 Sekunden und 10 Minuten**. Ohne SSH und ohne Neustart:
Das Relay speichert den Wert, nutzt ihn ab der nächsten Abfrage und behält ihn
über Neustarts und Updates hinweg.

- **Vorrang:** Ein in der App gesetzter Wert schlägt `POLL_INTERVAL`. Solange
  keiner gesetzt ist, fragt das Relay im Takt von `POLL_INTERVAL` ab (bzw. alle
  60 s, wenn das nicht gesetzt ist). Wird der App-Wert gelöscht
  (`DELETE /v1/poll-interval`, siehe unten), gilt wieder `POLL_INTERVAL` — spätere
  Änderungen an der Konfigurationsdatei wirken dann wieder.
- **Lebensdauer:** Der Wert gehört zum Relay, nicht zum Haushalt — wird der
  Haushalt vom Relay entfernt, bleibt er erhalten. Ein Werksreset löscht ihn.
- **Wann langsamer sinnvoll ist:** Manche Steuerungen und manche Hosting-Setups
  davor reagieren empfindlich auf häufige Anfragen; eine volumenbegrenzte
  Verbindung ist ein weiterer Grund. Ein langsamerer Takt schont beides.
- **Wenn die Steuerung nicht erreichbar ist:** Eine fehlgeschlagene Abfrage
  (Verbindung abgelehnt, Zeitüberschreitung) wird einfach bei der nächsten
  planmäßigen Abfrage wiederholt — nie früher. Eine ausgefallene Steuerung oder
  ein Host, der das Relay blockiert, sieht also höchstens einen Versuch pro
  Intervall.

### Wie sich das Relay ausweist

Jede Anfrage des Relays an deine Steuerung — die regelmäßigen Abfragen, die
Prüfung beim Koppeln, das Lesen der Dosiergrenzen — trägt den Header
`User-Agent: PoolPilot-Relay/<Version> (+https://poolpilot.eu)`, ebenso seine
Anfragen an die PoolPilot-Cloud und seine Update-Downloads. Ohne ihn ginge Gos
Standard `Go-http-client/1.1` hinaus — eine Kennung, die Hosting-Firewalls
(WAFs wie ModSecurity oder Imunify360) oft als Bot einstufen und sofort
sperren. Das betrifft Steuerungen im Internet, etwa die öffentlichen
Demo-Geräte der Hersteller; einer Steuerung in deinem eigenen LAN ist das egal.

Öffnest du die Weboberfläche der Steuerung aus der Ferne, reicht das Relay sie
unverändert durch: Die Steuerung sieht den `User-Agent` deiner App bzw. deines
Browsers. Nur eine Anfrage, die ohne einen (oder mit Gos Standard) ankommt,
bekommt den des Relays.

### Auswirkung auf Alarme

Alarme werden **einmal pro Abfrage** ausgewertet, das Abfrageintervall bestimmt
also direkt, wie schnell sie reagieren:

- Ein Messwert-Alarm (und seine Entwarnung) wird erst ausgelöst, wenn der Wert
  für seine **Entprellung** an **aufeinanderfolgenden Abfragen** außerhalb (bzw.
  wieder innerhalb) des Bereichs liegt — standardmäßig 3. Die Verzögerung liegt
  also bei etwa *Entprellung × Abfrageintervall*: rund 3 Minuten beim Standard
  von 60 s, 30 Minuten bei 10 Minuten und 9 Sekunden bei 3 Sekunden.
- Der Alarm **„keine aktuellen Daten"** ist zeitbasiert (standardmäßig 90 Minuten
  ohne erfolgreiche Abfrage) und wird direkt nach jeder Abfrage geprüft — ein
  Relay, das langsam, aber erfolgreich abfragt, wirkt also nie veraltet. Ein
  langsamer Takt verzögert ihn stattdessen: Ein Ausfall fällt bis zu ein
  Abfrageintervall nach diesem Fenster auf. Ist das Fenster **kürzer als das
  Abfrageintervall**, reicht schon eine einzige fehlgeschlagene Abfrage aus —
  halte das Fenster also länger als das Intervall.
- Erinnerungen an einen anhaltenden Zustand (die Ruhezeit, standardmäßig
  6 Stunden) sind ebenfalls zeitbasiert und ändern sich nicht mit dem
  Abfrageintervall.

Auch einige Hintergrundaufgaben laufen einmal pro Abfrage und warten daher auf
die nächste:

- ein Alarm, der nicht an die PoolPilot-Cloud zugestellt werden konnte, wird bei
  der nächsten Abfrage erneut versucht (hat die Cloud das Relay gebremst, bei
  der ersten Abfrage nach 30 Sekunden); ein Alarm, der direkt nach seiner
  Entwarnung zurückkehrt, kann bis zu 5 Minuten warten;
- eine Steuerungsänderung, über die die Cloud nicht informiert werden konnte,
  wird bei der nächsten Abfrage erneut versucht;
- eine neu hinzugefügte Steuerung zeigt ihre ersten Messwerte nach der nächsten
  Abfrage.

Bei 10 Minuten kann jedes davon bis zu 10 Minuten dauern.

### Für App-Entwickler: die LAN-API

Über die LAN-API des Relays (und dieselben Routen durch den Fernzugriffs-Tunnel),
mit dem Bearer-Token eines gekoppelten Geräts. `GET` steht jedem gekoppelten
Gerät offen; `PUT` und `DELETE` sind dem Eigentümer vorbehalten, ein Gerät eines
Mitglieds erhält `403 {"error":"owner_required"}`:

- `GET /v1/poll-interval` → `{"seconds":60,"default_seconds":60,"overridden":false,"min_seconds":3,"max_seconds":600}`
  — `seconds` ist der aktuell geltende Takt, `default_seconds` der
  `POLL_INTERVAL`-Rückfallwert (der außerhalb der Grenzen liegen kann).
- `PUT /v1/poll-interval` mit `{"seconds":120}` → `200` und derselbe Body.
  Ganze Sekunden von 3 bis 600; alles andere ergibt
  `400 {"error":"poll_interval_out_of_range","min_seconds":3,"max_seconds":600}`,
  ein fehlender oder nicht ganzzahliger Wert `400 {"error":"bad_json"}`.
- `DELETE /v1/poll-interval` → `200` und derselbe Body: löscht den über die API
  gesetzten Wert, sodass das Relay wieder im Takt von `default_seconds` abfragt.
  Ist nichts gesetzt, gibt es ebenfalls `200`.
- Das nicht authentifizierte `GET /v1/info` meldet den geltenden Takt als
  `poll_interval_seconds`. Dieses Feld ist das **einzige** Fähigkeitssignal: Ein
  Relay, das die Einstellung noch nicht kennt, lässt es weg. Werte ein `404` auf
  `/v1/poll-interval` nicht als „älteres Relay" — über den Fernzugriffs-Tunnel
  kann ein `404` auch heißen, dass das Relay gerade nicht erreichbar ist.

## Erweiterte Einstellungen

Ein paar weitere Variablen existieren vor allem für Entwicklung, Tests und
Support. Auf einer normalen Installation zu Hause brauchst du sie nicht, und sie
zu ändern kann das Relay lahmlegen — setze sie nur, wenn du weißt, warum:

`STATE_PATH`, `MDNS_DISABLED`, `MDNS_VERBOSE_LOGS`, `FRPS_AUTH_TOKEN`,
`PAIR_URL_BASE`, `REPO_DL_BASE` — dazu die
nur im Container genutzten `RESTART_ON_RESET` und `HA_OPTIONS`, die das Image der
[Home-Assistant-App](home-assistant.md) für dich setzt (auf einer
systemd-Installation lässt du sie ungesetzt).

`TUNNEL_LISTEN` und `CTRL_FILTER_LISTEN` gibt es nicht mehr: Das Relay ignoriert
sie, weil die Loopback-Listener, die sie eingestellt haben, entfallen sind. Der
Fernzugriff läuft nur noch über die Ende-zu-Ende-verschlüsselte Verbindung.

`MDNS_VERBOSE_LOGS=1` aktiviert die INFO-Logs der Discovery-Bibliothek wieder
(siehe [Fehlersuche](troubleshooting.md#wiederkehrende-mdns-rfc6762-logzeilen));
standardmäßig sind sie aus.
