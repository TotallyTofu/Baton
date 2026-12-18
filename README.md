# Baton

Local AI engines, ComfyUI, games and game streaming take turns with your
NVIDIA GPUs on Windows, instead of crashing each other with out-of-memory
errors.

One Go binary (`baton.exe`): no installer, no cloud, no C toolchain. It runs
in the background with a tray icon and a web dashboard.

## What it does

- **Engines take turns.** When something needs the GPUs, baton waits for the
  current holder to finish its work (a generation, a ComfyUI job), releases it,
  checks that the driver shows the memory free, then starts the next engine.
- **Loads outside baton count too.** Pick a model in Unsloth Studio's own UI,
  load one in the Strata app, or run TabbyAPI's `start.bat` yourself, and
  baton releases whatever else holds the cards: the newest load wins.
- **Games free the GPUs.** A game from Steam, Epic, GOG, Xbox, EA, Ubisoft, an
  emulator, or a folder you add stops every engine (running work gets 15 s),
  and the LLM comes back after you quit.
- **Streams stay smooth.** While Apollo/Sunshine or Steam Remote Play is
  streaming (an NVENC session), ComfyUI is freed and new jobs wait; the LLM
  stays loaded while the encoding card keeps enough VRAM free.
- **Guests get room.** An app you name as a guest, such as
  [DigUp](https://github.com/ARahim3/DigUp)'s file indexer, gets the cards
  from the LLMs while it runs, and the LLM comes back when it is done.
- **Sees every process on every card.** NVIDIA's driver reports no
  per-process memory on Windows (WDDM), so baton reads Windows' own GPU
  counters (what Task Manager uses) and names every process holding VRAM.
- **System RAM too**: in use, cache, commit charge, the biggest users grouped
  by app, and each engine's own RAM.
- **One API for your LLMs.** An OpenAI-compatible gateway: ask for a model and
  baton brings up the engine that serves it, sending keep-alives while it loads
  so clients don't time out.
- **Engine logs and stats.** TabbyAPI's output in the dashboard, with the last
  request's decode and prompt speed, draft (MTP) acceptance and time to first
  token; the same from Strata's own figures, with its expert cache hits.
- **A dashboard with history**: memory over time per card, which model held
  the cards when, every switch with its timing, and per-request speeds and
  token counts (see [Dashboard](#dashboard)).
- **From your phone** over Tailscale, if you want it.

## Requirements

- Windows 10 or 11, NVIDIA GPU(s) with a current driver (`nvidia-smi` works).
- [Go 1.26+](https://go.dev/dl/) to build it.
- Any of the supported engines: [TabbyAPI](https://github.com/theroyallab/tabbyAPI),
  [Unsloth Studio](https://unsloth.ai), [Strata](https://github.com/Niko1221/Strata)
  (the app or the terminal), [Basalt](https://github.com/jesdga95/basalt),
  [ComfyUI](https://github.com/comfyanonymous/ComfyUI) (portable or Desktop).

## Set up

```powershell
git clone <this repo> baton
cd baton
go build -o baton.exe ./cmd/baton
copy baton.example.toml baton.toml    # then edit it: your engines, paths and GPUs
.\baton.exe config                     # checks the config
.\baton.exe                            # starts baton and opens the dashboard
.\baton.exe autostart on               # optional: start at login, no window
```

`baton.toml` lives next to `baton.exe`. Each `[[engine]]` says where the
engine answers, how to start it and which GPUs it uses (NVIDIA's numbering,
as in `nvidia-smi`). Delete the engines you don't use.

To run `baton` from any terminal, add its folder to your user `PATH`.

## Dashboard

`http://127.0.0.1:9797/` has two pages. Every figure on them is something
baton measured (the driver, Windows' counters, an engine's own log or API, the
gateway); where nothing was measured the page says so instead of guessing.

**Harbor**, what is on the cards:

- **The ticket counter**: collisions avoided (times a card was cleared and the
  driver showed it free before the next user got it), VRAM released, switches,
  drains, releases that ran aground, outside loads settled, refused switches,
  games, streams and guests, ComfyUI jobs held at the gate. Under it the last
  hour of requests: median decode speed and time to first token, p95 request
  time, requests per minute, what is waiting now, cache and draft acceptance
  rates.
- **The tide**: each card's memory over the last hour, 6 hours or day,
  stacked by who held it (each engine, a game, a stream, a guest, other
  apps, Windows, the driver), and system RAM with each engine's share.
- **Model timeline**: which model, game, stream, guest or hold had the cards, when.
- **Departures**: the change under way and the queue with their ticket
  numbers, everything on the cards (docked, moored, boarding, aground), and the
  recent voyages with how long each took and how much memory it freed.
- **Harbor log** (filter by kind or text), **the machines** (each card: memory by
  holder, load, temperature, power, the processes on it), **memory**
  (RAM, commit, cache), games, streams and guests, and **stowaways**:
  processes holding real VRAM that belong to no engine, game, stream or guest.

**Engines & requests**:

- **Engines**: each engine's state, model, last request speeds, VRAM and RAM,
  with Use, Release, Force stop and Log. Strata's card has a menu of its
  installed models: pick one and Load (or Use) has the Strata app bring it up.
- **KV pool**: TabbyAPI's cache pool and context window (from the server, or
  the load in its log) and the prompt tokens of each request in flight; the
  slots of a llama.cpp server when one answers `/slots`.
- **Throughput** (decode and prefill speed of each request, a line per
  model; prefill only for prompts of 1k+ new tokens, since shorter ones
  measure the request's overhead), **token
  ledger** (generated, fresh and cached tokens per hour, day, week and since
  the start), **leaderboard** per model, **recent requests**, and **context
  residency** (each request's tokens against its model's window).

Where request figures come from: TabbyAPI's log, when baton started TabbyAPI,
counts every request, including ones sent straight to its port, and so does
Strata's `/metrics`, whoever started it, and Unsloth Studio's API monitor
(`/api/inference/monitor`, with an API key and request logging on; requests
Studio passes on to another provider are left to that engine). Other engines'
requests are counted by
the gateway (token usage from the answer, llama.cpp's timings when it sends
them); requests sent to them directly are not seen. The counters, requests (7
days), timeline, voyages and how long each engine's starts took are kept in
`harbor.json` across restarts; the tide starts over.

## Modes

| Mode | When | What happens |
|---|---|---|
| normal | nothing below | engines take turns on demand |
| stream | Apollo/Sunshine or Steam has an NVENC session, or `baton hook stream-start` | ComfyUI finishes its job (up to 60 s), is freed, and new jobs wait; the LLM stays while the encoding card has ≥ `min_free_mib` free |
| game | a game process runs, or `baton hook game-start` | every engine is released; the gateway answers 503 |
| hold | `baton hold`, the tray's *Hold GPUs*, or the dashboard | same as game, until you release it |

A game or stream must be gone for 20 s (`linger`) before baton restores the
LLM, so launchers restarting a game don't bounce it. ComfyUI jobs that waited
run first; the LLM comes back after they finish.

A [guest](#guests) is not a mode: it runs beside any of them. While one
runs, the LLM engines stay off the cards in every mode, and the LLM comes
back once the guest and any game or hold are gone.

**Strict release.** After releasing an engine, baton waits up to
`release_wait` (60 s) for the driver to show its memory free. If it never does
(a stuck unload, a process that won't die), the engine is marked **aground**:
baton starts nothing else on those GPUs, since that could run out of memory,
and says why (the gateway answers `503` with `code: engine_aground`; ComfyUI
jobs wait). The mark clears by itself once the memory frees. **Force stop** on
the engine's card, or `baton reclaim ENGINE`, ends its server whatever its
release mode. Games and holds still release the other engines.
`strict_release = false` brings back the old behaviour: warn and start the
next engine anyway.

## Engines

**TabbyAPI.** Baton starts `start.bat` hidden and stops it by ending its
process tree, so a restart reloads exactly what `config.yml` says. If you start
TabbyAPI yourself, baton still finds it by its folder and port. Its output goes
to `%LOCALAPPDATA%\baton\logs\tabby.log`:

- **Log** on the tabby card in the dashboard shows it live, with the last
  request's stats on top (the card shows them too).
- `baton logs tabby -f` follows it in a terminal.
- `show_window = true` gives TabbyAPI its own console window instead.

When baton started TabbyAPI, a switch waits for exactly the requests it is
generating, read from this log, including ones sent to its port directly. If
you started it yourself (or with `show_window`) there is no log to read, and
baton goes by its GPU load instead.

Baton reads `api_tokens.yml` and `config.yml` again whenever they change, so a
key TabbyAPI regenerates works through the gateway right away.

**TabbyAPI's disk KV cache.** With ExLlamaV3 1.6.2 or later, TabbyAPI can keep
its KV cache on disk, so a conversation picks up where it left off after a
switch instead of reading its whole prompt again. In TabbyAPI's `config.yml`,
under `memory:`, set `sysmem_kv_cache` above 0 (the disk tier writes through
it) and `disk_cache_dir` to a folder on a fast drive; `disk_cache_size` caps
it (MB, for every model together) and `disk_cache_flush_on_idle: true` writes
the cache out whenever a request ends. Then:

- Before stopping TabbyAPI, baton waits until the cache stops changing on disk
  (up to `kv_flush_wait`, 20 s; 5 s at most when a game or hold needs the
  GPUs; Force stop doesn't wait). TabbyAPI writes each file under a temporary
  name and renames it when done, so anything cut off is lost, not corrupted.
- The tabby card and the KV pool panel show how full the cache is, how many
  tokens TabbyAPI found there when it loaded, and what it saved and restored
  since.

The disk cache is marked experimental in TabbyAPI. It holds your conversations'
content unencrypted, so put it somewhere only you can read.

**Unsloth Studio.** Studio stays open; baton unloads and reloads its model over
Studio's API, which needs a key: create one in Studio (Settings → API keys),
then `setx UNSLOTH_API_KEY "<key>"`. Without a key baton can still free the
GPUs (it stops the llama-server Studio runs the model in), but it can't load
the model back. Models the gateway may load by name go in `baton.toml` as
`[[engine.model]]`.

**Strata.** A big mixture-of-experts model: on this PC about 23 GB of VRAM
over both cards plus 20 GB of RAM, its experts mapped from the model files.
Strata's server stays up when baton releases it: `POST /unload` ends its
engine, which frees the VRAM and the RAM, and the next request (or baton)
loads it again. Baton loads Strata models through the Strata app, so keep the
app open:

- **Its models**: the run configs Strata's setup wrote
  (`%LOCALAPPDATA%\Strata\install\strata-<id>.json`). Pick one on the strata
  card in the dashboard, or `baton use strata --model <id>`; the gateway also
  loads one by its name or id. What was loaded comes back after a game.
- **Loading goes through the app**: when no server has the model, baton asks
  the Strata app to load it as its Load button does (with the cards, picture
  reading and resource profile saved for that model) and waits for the app's
  server. The app then shows the model, and its own API (`127.0.0.1:47831`,
  which clients such as the DeepSeek harness call) serves it: that API knows
  only the app's loads, so baton runs no Strata server of its own. With the
  app closed baton can't load Strata, and says so before it frees anything.
  Baton finds the app by its process (`strata-desktop.exe`); `url` is only
  where the gateway sends a request when no Strata server is up.
- **A server started some other way** (a run script, `strata launch`, or
  [Strata's MCP tool](https://github.com/Niko1221/Strata/blob/main/docs/MCP_SERVER.md)
  when an AI assistant starts a model, which baton names as such) is found by
  its command line and unloaded and reloaded over its API. When two servers
  could take the model, the app's comes first.
- **The Strata app's server**: a model you load in the app runs on a port
  of its own (18500 and up) with a new key each load. The app's runtime host
  lets other programs wait on and end its processes, but not read them, so
  baton knows the server by its port and the run config the app wrote for
  that load (`%USERPROFILE%\.strata\data\native-instances`), which names the
  key. Baton unloads and reloads it there; the app stays in charge of it.
- **What it is doing**: from `/metrics`, the request being read or generated
  and the ones waiting, so a switch waits for exactly those, plus every
  finished request for the dashboard, whether it came through the gateway,
  the app's chat or straight to the port.

A request sent straight to Strata while it is unloaded makes it load by
itself. Add baton to each run config so it asks for the cards first and loads
onto free ones:

```json
"before_load": ["C:\\path\\to\\baton.exe", "make-room", "strata"],
"before_load_strict": true,
"before_load_timeout_s": 900
```

`baton make-room strata` releases whatever shares Strata's cards (and
Strata's other server, if two run) and returns once they are free. During a
game, a hold or a guest it exits 75 and Strata answers that request `503`.
When baton isn't running it exits 0, so Strata still loads. The app copies a
run config when it loads a model, so the hook takes effect from the next
load. Strata's strict offline mode (`--offline`) refuses a `before_load`
command.

**Basalt.** One model, named in Basalt's `basalt_config.json`: its alias is
what the gateway answers to, and the pack's own name works too. Baton starts
`Launch-basalt.bat` hidden and stops it by ending its process tree, so a
restart reloads exactly what the config says — like TabbyAPI. If you start
Basalt yourself, baton still finds it by its folder and port. The `url` must
point where `basalt_config.json`'s `server.host` binds (loopback by default):
if Basalt binds another address, point the url there too, or baton can't
reach it. Its output goes
to `%LOCALAPPDATA%\baton\logs\basalt.log`; `show_window = true` gives it its
own console instead. The API key is the one the bat gives (`--api-key`), read
from the running process, so a key you change there works right away.

Basalt's server listens before its model is ready, so the card shows the load
under way and its progress. `/metrics` says what it is doing — the request
being read or generated and the ones waiting, so a switch waits for exactly
those — and feeds the dashboard every finished request, whether it came
through the gateway or straight to the port. `release = "unload"` keeps the
server up and ends its engine (freeing its VRAM) instead of stopping it. Only
one Basalt can run at a time: a request for its model frees whatever holds the
cards, and what was loaded comes back after a game.

**ComfyUI.** Release waits for the queue, then calls ComfyUI's `/free`. Baton
follows ComfyUI Desktop when it moves to another port. Install the **gate
node** so jobs wait for the GPUs instead of grabbing them, however they're
queued (the UI, the API, an agent): copy `integrations/comfyui-baton` into
ComfyUI's `custom_nodes` folder (for ComfyUI Desktop, the `custom_nodes`
folder under the base path you chose). When baton isn't running, jobs run as
they always did; Cancel in ComfyUI skips a waiting job.

## Games

Click **Games** in the dashboard (or *Manage games…* in the tray):

- **Library folders**: every program inside counts as a game (`D:\Games`).
- **Single games**: one program, wherever it is installed.
- **Never count**: launchers and tools that sit next to games.
- **Using your GPU**: programs holding VRAM that baton doesn't recognize, with
  one-click *Add game* / *Ignore*.
- **Built-in launchers**: Steam, Epic, GOG, Xbox, EA, Ubisoft and emulators,
  on by default.

*Add folder…* and *Add game…* open Windows' own picker (it may open behind the
browser), or paste a path. Changes apply at once and are saved in `games.json`
next to `baton.toml`. Regex rules for anything unusual go in `baton.toml` as
`[[claim]]`.

## Guests

Some apps need the cards for a while but can't wait their turn, like
[DigUp](https://github.com/ARahim3/DigUp), which indexes your files with
EmbeddingGemma 2 on llama.cpp's Vulkan backend. It spreads over every card
(about 2.2 GB with its vision part) and doesn't fit beside a big LLM. Name it
as a guest in `baton.toml`:

```toml
[[claim]]
name = "digup"
exe = ["digup.exe"]
args = '\bindex-service\b'   # the indexer; DigUp's search runs as the same exe
action = "guest"
```

When the guest starts:

- The loaded LLM (TabbyAPI, Unsloth or Strata) finishes its request (up to
  `[policy.guest] drain`, 60 s), saves its disk KV cache, and is released.
- No LLM may load while it runs: the gateway answers `503` with
  `code: gpu_reserved`, and an LLM started by hand is released again.
- ComfyUI stays: it loads models per job and fits them into what is free.
  Games and streams work as usual.
- When the guest has been gone for `linger` (20 s), the LLM comes back, or
  once a game or hold that is also running ends.

Baton reacts to the process, not the clock: DigUp's *Index only at set hours*
decides when its indexer runs. `args` is a regex on the command line, which
baton reads only for processes whose `exe` or `path` already matched.

A Python app is harder: it runs as `python.exe`, and `python app.py` names
no folder. `dir` is a regex on the folder the process runs in, read the same
way. Qwen3-TTS (6-7 GB on one card) as a guest while its studio or
audiobook converter is open:

```toml
[[claim]]
name = "qwen3-tts"
exe = ["python*.exe"]
dir = '(?i)\\(qwen3-TTS-Studio|Qwen3-Audiobook-Converter)$'
args = '\b(qwen_tts_ui|app|audiobook_converter)\.py\b'   # not tests or pip runs there
action = "guest"
```

A venv's `python.exe` starts the real interpreter as a child; both match and
show as one guest. The LLM is released when the app starts, before it loads
its model, and stays off until the app closes.

## Gateway

Point OpenAI-compatible clients (OpenWebUI, Hermes, scripts) at:

```
base URL  http://127.0.0.1:9799/v1
API key   the output of: baton key
models    each engine's model plus the aliases in `serves` and [[engine.model]]
```

A model that isn't loaded is started for the request. Streaming requests get
`: baton: starting tabby, 10s (usually 45s)` comments while they wait (the
usual time is the median of that engine's measured starts). During a game or hold,
or while a guest runs, the gateway answers `503` with `code: gpu_reserved` and
`Retry-After: 60`; while
an engine is aground, `503` with `code: engine_aground` and `Retry-After: 30`.

Hermes (and other agents) send side tasks such as context compression,
session titles and vision to auxiliary models. Leave those on the main model:
pointed at a second local model behind the gateway, every one of them swaps
the cards to it and back.

## Streaming (Apollo, Sunshine, Moonlight, Steam Remote Play)

Nothing to set up: baton sees the stream's NVENC session. To switch modes
before the encoder starts, you can also add prep commands in Apollo/Sunshine
(Configuration → General → Command Preparations):

```
do:   "<path to>\baton.exe" hook stream-start --source apollo
undo: "<path to>\baton.exe" hook stream-end --source apollo
```

`baton hook` always exits 0, so it never stops a stream from starting.

## From your phone (Tailscale)

Set `[remote] tailscale = true` and baton also answers on this PC's Tailscale
address, for Tailscale devices only: your LAN still can't reach it. The
dashboard shows the addresses to use under *On your phone*. Run
`baton firewall` once (it asks for admin) so Windows Firewall lets Tailscale
devices in. The dashboard has no password, so anyone on your tailnet can use
it; the gateway still needs its key.

## Commands

```
baton                                         start baton and open the dashboard
baton start | stop | daemon [--no-tray]       run it
baton status [--json] | gpus | events [-f]    look
baton logs ENGINE [-f] [-n N]                 an engine's output
baton use ENGINE [--model M]                  give an engine the GPUs
baton release ENGINE | free                   give them back
baton reclaim ENGINE                          force-stop an engine stuck holding VRAM
baton hold [--reason R] [--for 2h] | unhold   reserve the GPUs yourself
baton hook stream-start|stream-end|game-start|game-end [--source S]
baton make-room ENGINE                        free the GPUs for an engine about to load by itself
baton key | config | autostart on|off | firewall | version
```

## Files

| Path | What |
|---|---|
| `baton.toml` (next to the exe) | your config (start from `baton.example.toml`) |
| `games.json` (next to the exe) | the game list you edit in the dashboard |
| `%LOCALAPPDATA%\baton\events.jsonl` | everything baton did and why |
| `%LOCALAPPDATA%\baton\logs\<engine>.log` | output of engines baton started |
| `%LOCALAPPDATA%\baton\gateway.key` | gateway API key |
| `%LOCALAPPDATA%\baton\state.json` | pending restore and holds, kept across restarts |
| `%LOCALAPPDATA%\baton\strata-model.json` | the Strata model baton loads (the one picked or last loaded) |
| `%LOCALAPPDATA%\baton\harbor.json` | the dashboard's history: counters, requests, timeline, voyages |

## Two cards, fewer swaps

Engines that share a card take turns; engines on different cards don't. With
two GPUs you can often avoid swapping entirely: for example ComfyUI on GPU 0
(`gpus = [0]`, `--cuda-device 0`) and a small Unsloth model on GPU 1
(`gpus = [1]`, `gpu_ids = [1]` in its `[engine.model]` extra). Only a model
that needs both cards then triggers a swap.

## Status

Young and built for one workstation first: tested daily on Windows 11 with an
RTX 5070 Ti and an RTX 3060 (driver 617), running TabbyAPI (ExLlamaV3),
Unsloth Studio, Strata 0.1.47 (app 0.2.2), ComfyUI Desktop,
Steam/Epic/standalone games and Apollo streaming. Linux is not supported. Issues and pull requests are welcome.

## Development

```powershell
.\scripts\check.ps1                   # gofmt, vet, build, every test (fresh, random order), the dashboard's scripts
git config core.hooksPath .githooks   # once per clone: the same checks before every commit
```

CI runs `scripts\check.ps1` on Windows for every push and pull request. The
broker and gateway tests describe their own cards instead of reading this
PC's, so they pass or fail the same whatever is loaded; the tests that read
an NVIDIA card or TabbyAPI's own log skip on a machine without one.

## Uninstall

`baton autostart off`, `baton stop`, delete the gate node from ComfyUI's
`custom_nodes`, this folder, and `%LOCALAPPDATA%\baton`. If you ran
`baton firewall`, remove the "Baton (Tailscale devices)" rule in Windows
Defender Firewall.

## Acknowledgements

Baton was inspired by [Berth](https://github.com/T-Crypt/berth) by T-Crypt, a
VRAM lease broker for Linux, and the
[r/LocalLLaMA discussion](https://www.reddit.com/r/LocalLLaMA/comments/1xahi82/) around it.
Ideas taken from Berth: engines leasing the card in priority order, waiting
for a ComfyUI job to finish before a handoff, treating games as holders of the
card, and the launcher-folder rules for spotting games. The dashboard's harbor
look and its panels (ticket counter, tide, model timeline, departures, KV
pool, token ledger, leaderboard, context residency) follow Berth's harbor
dashboard. Later, with its author's blessing: reading Strata from `/health`,
`/metrics` and `/slots`; how long each engine's starts usually take, measured
rather than guessed; Epic Online Services not counting as a game; no process
read as holding more VRAM than its card has; and the Hermes advice above.
Baton is a separate implementation (no Berth code), written for Windows and
multiple GPUs.

## License

Apache License 2.0. See [LICENSE](LICENSE).
