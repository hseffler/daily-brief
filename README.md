# Daily Brief

An agentic daily brief generator in Go. Every morning it gathers information
from your configured sources with an LLM agent (Mistral API) that uses tools,
writes a concise brief, and delivers it to your Telegram chat.

The project layout follows the conventions of
[hostmonitor](../hostmonitor): `cmd/` package with tests alongside, YAML
config with an `.example` file, logrus logging, a Makefile with
`GOOS`/`GOARCH` overrides, and a systemd service + timer for scheduling.

## What it does

1. An agent loop (Mistral `chat/completions` with tool calling) wakes up and
   reads the configured sources using the following tools:
   - **`fetch_webpage`** — downloads a web page or RSS feed (e.g. zeit.de,
     spiegel.de, taz, welt) and returns its readable text (headlines/article
     teasers, one heading/body per line). RSS/XML feeds are detected
     automatically and rendered as a simple headline list. Only **public
     https URLs** are fetched (no plain http, no private/loopback addresses,
     on every redirect hop too) — the URL comes from the LLM, so this bounds
     what a prompt-injected page can make the agent probe.
   - **`get_new_emails`** — fetches mails from your Posteo mailbox over IMAP
     (TLS) that arrived within the configured `since_hours` window (default
     24h, matching the daily schedule; IMAP `SINCE` matches by calendar date
     only, so at the 05:00 run this covers everything since yesterday 00:00).
     The mailbox is opened read-only (no `\Seen` flags are set). "Newest" is
     decided by the IMAP **internal (receive) date**, not the sender-controlled
     `Date:` header. Snippets come from the first `text/plain` MIME part
     (HTML-only mails fall back to their `text/html` part with tags stripped).
     The tool is
     **stateless** — no state file: if more mails arrive than `max_messages`,
     only the newest are briefed, and a delayed or repeated run may report
     mails from the window again.
   - **`get_pv_status`** — reads your in-house SMA PV system via **SMA
     Speedwire (UDP)** — the same library evcc uses
     (`gitlab.com/bboehmke/sunny`), no external exporter: current PV
     production, battery state of charge, battery voltage/current/power,
     grid feed-in/draw, and today's/total yield.
   - **`get_ev_status`** — reads your VW group electric vehicle (ID.3 and
     friends) via the **VW EU Data Act portal** (evcc's "drivesomethinggreater"
     approach): battery state of charge, estimated range, charging status and
     odometer, including the age of the data.
   - **`get_pet_status`** — reads your cats' inside/outside location from
     your **SureFlap cat flap** (Connect line, via the Sure Petcare cloud
     API — unofficial, the same API the app and Home Assistant's surepetcare
     integration use; client library:
     [go-sure](https://github.com/perbu/go-sure)): for each pet, inside or
     outside, and since when the location last changed.
   - **`get_weather_forecast`** — fetches a 7-day weather forecast from the
     free **Open-Meteo** API (no API key required, uses DWD ICON models for
     Central Europe): per-day condition, min/max temperature, precipitation
     amount and probability, and sunshine duration.
   - **`get_tv_news_schedule`** — fetches the coming day's program of ARD
     (Das Erste) and ZDF from their public program APIs (no account needed)
     and checks whether the late news editions **heute-journal** (ZDF) and
     **tagesthemen** (ARD) start early, within a configured window (default
     21:15–21:30).
2. The model writes the final brief (English by default, configurable) with
   emoji-rich formatting: 📰 *Top news* (sorted into 🏛️ Politics, 💶 Economy,
   ⚽ Sports, 🎭 Culture categories, deduplicated across sources),
   📧 *Emails*, ☀️ *PV system*, 🚗 *Car*, 🐱 *Cats*, 🌤️ *Weather* (7-day table in
   `<pre>`), 📺 *TV news* (ready-made copy-pasteable `<pre>` block from the
   tool, copied verbatim — always at least 5 lines: header, one line per
   late-news edition with start–end time, channel and show, ⏰ on the edition
   inside the configured window, plus window and legend lines; the heute
   re-watch tip when nothing is in the slot), and a 🔮
   one-line outlook. Multiple news sources covering the same story
   are merged into a single bullet — no duplicate headlines.
3. The brief is printed to stdout and sent to your Telegram chat, chunked to
   fit Telegram's 4096-unit message limit (counted in UTF-16 code units, so
   emoji count double; chunks prefer newline boundaries, never split an
   HTML tag and never split a `<pre>` block across two messages — a cut that
   would land inside a block is moved before it, together with the section
   header line above). `<pre>` blocks shorter than 4 lines are sent as plain
   lines instead: Telegram clients add their own copy button to `<pre>`
   blocks, and on Android the copy controls reliably show only for blocks of
   a few lines, while plain lines are copyable via the normal message menu.
   Messages are sent with Telegram's HTML parse mode, so the
   brief's <b> section headers render bold; the rest of the formatting relies
   on emojis, Unicode symbols and spacing. If Telegram rejects the markup,
   the affected chunk is resent as plain text. Rate limits (HTTP 429) and
   server errors (5xx) are retried with backoff; the Mistral API client
   retries transient 429/5xx/network errors the same way, so one hiccup does
   not lose the day's brief. If brief generation itself fails, a short
   failure notice is sent to the chat before the run exits non-zero.

All URLs, credentials and API keys live in the YAML config — never in code.

## Quick start

```bash
# 1. Build
make build

# 2. Configure
cp daily-brief.yaml.example daily-brief.yaml
$EDITOR daily-brief.yaml

# 3. Run once
./build/daily-brief -config daily-brief.yaml

# 4. Run daily at 05:00 via systemd (requires root)
sudo make install
```

## Configuration

See [daily-brief.yaml.example](daily-brief.yaml.example) for all options with
comments. The important ones:

| Key | Purpose |
| --- | --- |
| `mistral.api_key` | Mistral API key (https://console.mistral.ai/) |
| `mistral.model` | e.g. `mistral-5-flash`, `mistral-5-nano`, `mistral-large-4`, `mistral-medium-latest` |
| `mistral.temperature` | 0–2, default 0.3; the Mistral 5 reasoning models (`mistral-5-flash`, `mistral-5-nano`) only accept `1.0` |
| `brief.language` | `en` or `de` |
| `prompts.system` / `prompts.user` | prompt templates (see below) |
| `sources.web` | list of `{name, url}` news pages or RSS feeds |
| `sources.email` | Posteo IMAP: host `posteo.de`, port `993`, username = full address, password = **app password** |
| `sources.sma` | inverter host (empty = discover), password (default `0000`), serial, interface, timeout |
| `sources.weather` | Open-Meteo: `latitude`, `longitude`, `timezone`, `days` (default 7) |
| `sources.ev` | VW group EV via the EU Data Act portal: `brand` (default `Volkswagen`), `user`, `password`, optional `vin`, timeout |
| `sources.pets` | Cats via the SureFlap cat flap (Sure Petcare cloud API): `email`, `password` (your Sure Petcare account), `timezone` (default `Europe/Berlin`) |
| `sources.tv` | TV news: `window_start`/`window_end` (default `21:15`/`21:30`), `timezone` (default `Europe/Berlin`), timeout |
| `telegram.token` / `telegram.chat_id` | Bot token from @BotFather; chat id via `getUpdates` |

### Posteo (email source)

Posteo requires an **app password** for mail clients: log in at posteo.de →
*Settings → "Password and security" → "App passwords"* and create one. The
username is your full Posteo address (`you@posteo.de`). The mailbox is opened
read-only (no `\Seen` flags are set).

### SMA PV system (Speedwire)

`get_pv_status` speaks **SMA Speedwire** (UDP, port 9522) natively — the same
approach and library as [evcc](https://github.com/evcc-io/evcc)
(`gitlab.com/bboehmke/sunny`). No external exporter (Speedwire daemon, Home
Assistant, ...) is needed.

- Point `sources.sma.host` at the device's IP or hostname on your LAN. With no
  `host`, devices are discovered via Speedwire multicast; `sources.sma.serial`
  selects one by serial number.
- `sources.sma.password` is the inverter's **user password** (max 12
  characters; SMA's factory default is `0000`, the same default evcc uses).
- Battery-capable inverters (**Sunny Boy Storage**, **Sunny Island**, **Sunny
  Tripower Smart Energy**) are read actively with that password; they report
  PV power, battery state of charge, battery voltage/current, grid power and
  energy counters.
- Plain **Sunny Boy/Tripower** inverters are read the same way, but report no
  battery and no grid exchange: their current AC output is shown as PV
  production, and the grid feed-in/draw line is n/a (an SMA Energy Meter
  would be needed for that).
- **SMA Energy Meter / Sunny Home Manager 2.0** broadcast their measurements
  via Speedwire multicast and need no password; they report grid power
  (import/export, per phase) and energy counters.
- The brief uses (via the sunny value IDs): `PvPower` (hybrids; plain
  inverters fall back to `ActivePowerPlus`, their current AC output),
  `BatteryCharge` (SOC), `BatteryVoltage` × `BatteryCurrent` (battery power,
  evcc's derivation), `BatteryTemperature`, `GridPowerImport`/
  `GridPowerExport` (inverters) or `ActivePowerPlus`/`ActivePowerMinus`
  (energy meters), `ActiveEnergyPlusTodayKWh` (yield today),
  `PvEnergyTotalKWh`, `BatteryEnergyChargeKWh`/`BatteryEnergyDischargeKWh`,
  `GridEnergyImportKWh`/`GridEnergyExportKWh`. The raw watt-second counters
  (`ActiveEnergyPlus`/`ActiveEnergyMinus`) are only interpreted as grid
  energy on **energy meters** — on a plain inverter the same counter is the
  PV yield and must not be reported as grid import.

Note: ennexOS devices (Tripower X, Sunny Boy Smart Energy) speak a different
protocol and are not covered.

### Electric vehicle (VW EU Data Act portal)

`get_ev_status` reads your VW group electric vehicle (VW ID.3, e-Golf, e-Up,
and Audi/Skoda/Seat/Cupra models) from the **VW EU Data Act portal**
(`https://eu-data-act.vwgroup-datahub.com`) — the same data source evcc's
`drivesomethinggreater` vehicle type uses, since VW retired third-party access
to the old WeConnect app API. There is no standalone Go library for the portal;
the client in `cmd/vw.go` is a minimal port of evcc's implementation.

Prerequisite (one-time, in a browser): log in at the portal with your
Volkswagen ID, confirm the consent screen, link the vehicle and enable the
continuous data request (every 15 minutes). Without this the portal returns no
data.

```yaml
sources:
  ev:
    enabled: true
    brand: "Volkswagen"          # Volkswagen, Audi, Skoda, Seat or Cupra
    user: "you@example.com"      # your Volkswagen ID (email)
    password: "YOUR_VW_ID_PASSWORD"
    # vin: "WVWZZZ..."           # optional: select the vehicle by VIN (first linked vehicle when empty)
```

The tool returns: battery state of charge, estimated range, charging status
(not plugged in / plugged in / charging) and odometer. The portal is not a
live API: it stores a dataset roughly every 15 minutes, and only while the
vehicle is active (driving or charging) — a parked car's values may be hours
old, which the tool output states explicitly.

### Cats (SureFlap cat flap)

`get_pet_status` reads the inside/outside location of your cats from your
**SureFlap cat flap** (Connect line: Cat Flap Connect + Sure Petcare Hub) via
the **Sure Petcare cloud API**, using the
[go-sure](https://github.com/perbu/go-sure) Go library. Sure Petcare
publishes no official developer API for these products; the library talks to
the reverse-engineered app API — the same one the Sure Petcare app and Home
Assistant's surepetcare integration use.

```yaml
sources:
  pets:
    enabled: true
    email: "you@example.com"       # your Sure Petcare account email
    password: "YOUR_SUREPETCARE_PASSWORD"
    timezone: "Europe/Berlin"      # IANA zone for the rendered times (default Europe/Berlin)
```

The location is tracked by the flap: every passage through it updates the
pet's whereabouts (near real-time), and it can be overridden manually in the
app. A cat that goes through a window or a human door is not accounted for.
The tool reports each pet's location and when it last changed; the brief
renders it as a 🐱 "Cats" section (🏠 inside, 🌳 outside).

### Weather (7-day forecast)

`get_weather_forecast` uses the **Open-Meteo** forecast API — free and no API
key required. Configure your location:

```yaml
sources:
  weather:
    enabled: true
    latitude: 52.5200        # your location (example: Berlin)
    longitude: 13.4050
    timezone: "Europe/Berlin" # optional; the location's timezone when empty
    days: 7                  # forecast days (max 16)
```

The tool returns per day: weather condition (WMO code mapped to text),
min/max temperature, precipitation amount and probability, and sunshine
duration in hours. Values the API reports as `null` (unavailable) are omitted
from the output instead of being shown as 0. The brief renders this as a
compact 7-day table inside a `<pre>` monospace block, one line per day, with
a weather emoji (☀️ 🌤️ ⛅ ☁️ 🌧️ 🌦️ ❄️ ⛈️ 🌫️).

### TV news (heute-journal / tagesthemen)

`get_tv_news_schedule` fetches the coming day's program of **Das Erste**
(ARD) and **ZDF** and checks whether the late news editions start early —
within the configured window (default **21:15–21:30**). The sources are the
broadcaster's own public program APIs, free and without an account:

- ARD: `https://programm-api.ard.de/program/api/program?day=…`
- ZDF: `https://api.zdf.de/cmdm/epg/broadcasts?tvServices=zdf&from=…&to=…`
  (authenticated with the public token ZDF's own web player ships;
  `sources.tv.zdf_api_key` overrides it)

```yaml
sources:
  tv:
    enabled: true
    window_start: "21:15"   # report editions starting from here ...
    window_end: "21:30"     # ... to here (both inclusive)
    timezone: "Europe/Berlin"
```

The tool checks the current day (the day the brief runs). The tool output
ends with a ready-made monospace block inside `<pre>` tags that the prompt
tells the model to copy into the brief verbatim. The block always has at
least 5 lines — a header with date and timezone, one line per show (its
editions, or a "not scheduled" / "schedule unavailable" status line), the
window line and the ⏰ legend — one line per edition (start–end time,
channel, show), with a trailing ⏰ marking the edition that starts inside
the window:

```
<pre>Late news · 2026-10-29 · Europe/Berlin
21:30–22:00 · ZDF · heute journal ⏰
23:30–00:15 · ARD · tagesthemen
Window 21:15–21:30
⏰ = starts inside the window</pre>
```

The height guarantee and the verbatim copy matter because Telegram clients
show their copy controls for `<pre>` blocks only when the block is a few
lines tall (short blocks sometimes get no copy controls on Android), and the
delivery chunker never splits a `<pre>` block across two messages. Blocks
shorter than 4 lines are degraded to plain lines before sending.

If nothing starts inside the window, a line after the block suggests
re-watching **heute** (19:00) in the ZDF Mediathek. Overnight repeats of the
previous evening (e.g. the ~00:20 heute journal repeat) are ignored — the
tool checks the day's own program from 06:00 on. The short late-night bulletin
**heute journal update** (aired on some days, e.g. Mondays at 23:50) is a
different program and is not reported as heute journal.

### RSS feeds as news sources

The `fetch_webpage` tool automatically detects RSS feeds (by the presence
of `<item>` elements) and Atom feeds (by `<entry>` elements) and extracts
the headlines as a simple bullet list.
This is the recommended way to read news sites that block scrapers.
Note the fetch policy: only public **https** URLs are fetched (plain http
and private/loopback addresses are refused, including on redirects).

| Site | Main page | RSS feed (use this) |
| --- | --- | --- |
| DIE ZEIT | `https://www.zeit.de/` (bot-protected) | `https://newsfeed.zeit.de/index` |
| taz | `https://www.taz.de/` | `https://www.taz.de/rss.xml` |
| WELT | `https://www.welt.de/` | `https://www.welt.de/feeds/topnews.rss` |
| Der Spiegel | `https://www.spiegel.de/` | works directly |

## Customizing the prompts

The prompts sent to the LLM live in the config under `prompts:` — edit them
there, no code changes needed:

- `prompts.system` — the system prompt (role, rules, output format).
- `prompts.user` — the user prompt that kicks off the run.

Available placeholders, filled in by the program:

| Placeholder | Replaced with |
| --- | --- |
| `{date}` | today's date (`YYYY-MM-DD`) |
| `{language}` | the brief language (`English`/`German`) |
| `{sources}` | the generated list of the enabled sources and their tools |

When a prompt is empty, the built-in default is used (the example config
carries the same text). The `{sources}` block is generated from the enabled
sources so it cannot drift out of sync.

## Scheduling

The binary runs once per invocation (generate + deliver + exit), which makes
it a natural fit for a systemd timer:

- `daily-brief.service` — `Type=oneshot`, runs as the dedicated `daily-brief`
  user, config at `/opt/daily-brief/daily-brief.yaml`, hardened
  (`NoNewPrivileges`, `ProtectSystem=strict`, …). `TimeoutStartSec=20min`
  bounds the run and stays above the in-code 15-minute deadline so the
  graceful shutdown fires first.
- `daily-brief.timer` — runs the service daily at 05:00 (`Persistent=true` to
  catch up after downtime). Change `OnCalendar` to adjust the time.

```bash
sudo make install                 # builds, installs binary + units, enables timer
sudo systemctl list-timers daily-brief.timer
sudo journalctl -u daily-brief.service -f   # watch the runs
sudo systemctl start daily-brief.service    # trigger a manual run
```

`make install` creates the `daily-brief` system user (idempotent) and copies
the example config to `/opt/daily-brief/daily-brief.yaml` if none exists.
The binary and install directory stay root-owned; the config — which carries
all secrets — is chowned to the service user with mode `600`.

## Development

```bash
make test          # go test -v ./...
go test -race ./...# including the race detector
go vet ./...
gofmt -l cmd/      # should print nothing
./build/daily-brief -config daily-brief.yaml -verbose   # debug logging
```

The code is structured for testability the same way as hostmonitor: the LLM
client is behind the `ChatClient` interface, email fetching behind
`EmailFetcher`, and every HTTP client (Mistral, SMA, Telegram, web fetch) is
injectable, so tests run against `httptest` servers and never touch the real
network.

## Troubleshooting

- **`mistral.api_key is required`** — fill in `daily-brief.yaml`.
- **Telegram delivery fails** — check token/chat id; run with `-verbose`.
- **Email: login failed** — Posteo needs an *app password*, not your account
  password. Username must be the full address.
- **SMA: no device responding at `host`** — check the IP; with no `host`,
  discovery needs multicast (239.12.255.254:9522) to work on your LAN — some
  switches block it. Set `sources.sma.serial` to pick a discovered device.
- **SMA: login failed** — check `sources.sma.password` (the inverter's *user*
  password, default `0000`, max 12 characters).
- **SMA: energy meter does not respond** — the Energy Meter / Home Manager
  only sends broadcasts; make sure nothing blocks UDP port 9522 between the
  device and this host.
- **EV: login failed** — check `sources.ev` `user`/`password` (your Volkswagen
  ID credentials) and `brand`.
- **Pets: login failed** — check `sources.pets` `email`/`password` (your Sure
  Petcare account credentials — the app login).
- **EV: "no EU Data Act data request is configured"** — complete the one-time
  portal setup (log in at https://eu-data-act.vwgroup-datahub.com, link
  the vehicle, enable the continuous data request).
- **EV: data is hours old** — the portal only delivers data while the car is
  active (driving or charging); this is expected for a parked car.
- **zeit.de returns 403** — the main site uses JavaScript bot protection
  (Centinel Analytica). Use the RSS feed at `https://newsfeed.zeit.de/index`
  instead (the default in the example config).
- **`fetch_webpage` refuses a URL** — only public https URLs are fetched;
  plain `http://` sources and private/loopback addresses are rejected.
  Point `sources.web` at the site's https page or feed URL.
- **Paywalled news** — spiegel.de only exposes teasers to anonymous fetches;
  the brief summarizes what is publicly visible.
