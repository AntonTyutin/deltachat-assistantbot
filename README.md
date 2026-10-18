# Assistant Bot for DeltaChat Messenger

Personal DeltaChat LLM assistant for group chats. The bot follows the language used in each chat.

The bot keeps structured memory about participants and chats, stores the last 20 raw messages per chat, updates topics and profiles, answers only when reply rules say it should, and persists application data in encrypted SQLite fields. Optional [MCP](https://modelcontextprotocol.io/) servers extend it with external tools: each server can run locally over **stdio** (a subprocess with JSON-RPC on stdin/stdout) or remotely over **streamable HTTP**. Tool names are exposed to the LLM with a `serverId__toolName` prefix.

## Requirements

- Go 1.25 or newer
- `deltachat-rpc-server` on `PATH` (or set `DELTACHAT_RPC_SERVER_COMMAND`)
- An OpenAI-compatible LLM API (`LLM_BASE_URL`, `LLM_API_KEY`)

Install the RPC server, for example:

```sh
cargo install --git https://github.com/chatmail/core deltachat-rpc-server --locked
```

For stdio MCP servers, the configured `command` must be on `PATH` (or use an absolute path). For streamable HTTP, the bot needs network access to the MCP URL.

## Build

From the repository root:

```sh
go build -o assistantbot ./cmd/bot
```

The bot starts `deltachat-rpc-server` as a subprocess over stdio; account data lives under `DC_ACCOUNTS_PATH` (default `/data/deltachat-accounts`).

## Configuration

Copy `.env.example` to `.env` and fill in at least:

- `ASSISTANT_BOT_DB_KEY` — long random secret for database encryption
- `LLM_API_KEY` — provider API key

Optional:

- `DC_ACCOUNTS_PATH` — DeltaChat account storage (default `/data/deltachat-accounts`)
- `DELTACHAT_RPC_SERVER_COMMAND` — path to `deltachat-rpc-server` (default `deltachat-rpc-server`)

Optional tool configuration: set `ASSISTANT_BOT_MCP_SERVERS_FILE` to a YAML file with a top-level `mcpServers` object. Entries can be MCP servers (`stdio`, `streamable-http`, `sse`) or OpenRouter [server tools](https://openrouter.ai/docs/guides/features/server-tools/overview) (`openrouter_tool`). Example:

```yaml
mcpServers:
  web_search:
    type: openrouter_tool
    tool: web_search
    tasks:
      - generate_chat_reply
    parameters:
      max_total_results: 3
  example:
    type: streamable-http
    url: http://127.0.0.1:3000/mcp
    headers:
      Authorization: Bearer token
    tools_filter: "^search_|^fetch_"
    system_prompt_append: Optional extra guidance for this server's tools.
  local-tool:
    type: stdio
    command: python
    args:
      - -m
      - my_mcp_server
    env:
      API_KEY: secret
```

For MCP servers, tool names exposed to the LLM are prefixed: `serverId__toolName`. OpenRouter server tools use native types such as `openrouter:web_search` and are executed by OpenRouter (no client-side handler).

Per-server `tools_filter` (MCP only) is an optional regular expression matched against each tool's original name (before the `serverId__` prefix); only matching tools are exposed to the LLM. Omit it to include all tools from the server.

Optional `tasks` limits which LLM tasks include tools from that entry (`generate_chat_reply`, `chat_with_tools`, …). MCP servers without `tasks` are included in all tool-using tasks. `openrouter_tool` entries require `tasks`.

Per-server `system_prompt_append` is appended for tool calls on top of the `generate_chat_reply` prompt from the YAML file (or `default` if that key is missing). Invalid entries or unreachable MCP servers are skipped; the bot logs warnings and continues without those tools.

## Usage

Load environment variables from `.env`, then run commands (for example `set -a && source .env && set +a`).

One-time account setup (requires a DeltaChat setup QR string):

```sh
./assistantbot setup-account --qr-data "DCACCOUNT:..."
```

This configures the single DeltaChat account on the RPC server and prints its address. It does not start the event loop.

Run the bot:

```sh
./assistantbot run
```

`run` uses the only account on the server. If no account exists yet, startup fails with a clear error.

Other commands:

```sh
./assistantbot invite-link
./assistantbot edit-profile --name "Helper Bot" --bio "Your group assistant" --photo /path/to/avatar.jpg
```

Any subset of `--name`, `--bio`, and `--photo` is allowed for `edit-profile`.

List chats of the running bot (id, type, name), e.g. to find chat ids for notify targets:

```sh
./assistantbot list-chats            # table
./assistantbot list-chats -o json    # JSON
```

`list-chats` is a client of the bot's internal admin API (see below), so the bot must be running and the command must run where that loopback address is reachable (in Docker: inside the bot container). Other CLI commands start their own RPC server and need the bot stopped.

## Admin API

The running bot serves an internal HTTP API on `ASSISTANT_BOT_ADMIN_ADDR` (default `127.0.0.1:8092`; it cannot be disabled). It has no authentication, so the bot refuses to start if the address is invalid or the host is not loopback. Do not publish this port. Stdio MCP servers run in the same container and can reach it too, but they already run as the bot user with access to its data.

- `GET /api/chats` → `[{"id":12,"type":"group","name":"Home"}, ...]`

## Notify API

External systems (e.g. Home Assistant) can send notifications into preconfigured chats. The text and an optional file go to the chat as is, without the LLM, with an optional prefix `ASSISTANT_BOT_NOTIFY_PREFIX` (default none, e.g. `🏠`).

Enable it with:

- `ASSISTANT_BOT_NOTIFY_ADDR` — listen address, e.g. `:8091` (empty = disabled)
- `ASSISTANT_BOT_NOTIFY_TOKEN` — bearer token
- `ASSISTANT_BOT_NOTIFY_TARGETS` — JSON object of alias (`[a-z0-9_-]+`) to chat id, e.g. `{"home": 12, "anton": 7}`; a chat can be direct or a group
- `ASSISTANT_BOT_NOTIFY_TMP_DIR` — upload dir (default `/data/tmp`); must not be the DeltaChat blob dir
- `ASSISTANT_BOT_NOTIFY_RATE_PER_MINUTE` — per target (default 30)

`POST /api/notify` with `Authorization: Bearer <token>` and form fields `target`, `text` (up to 2000 characters; optional with a file), `voice` (`1` sends audio as a voice message) and `file` (one file, multipart only):

```sh
curl -H "Authorization: Bearer $TOKEN" -d target=home --data-urlencode "text=Door open" http://127.0.0.1:8091/api/notify
curl -H "Authorization: Bearer $TOKEN" --form-string target=home --form-string "text=Motion" -F file=@snap.jpg http://127.0.0.1:8091/api/notify
```

- Files up to 20 MB. The type is detected from the content: JPEG, PNG, GIF, WebP images; MP3, Ogg (Opus/Vorbis), M4A/AAC, WAV audio.
- Errors: 401 bad token, 400 unknown target / too long text / empty request, 413 too large, 415 unsupported body or file type, 429 rate limit, 502 send failed.
- Sent notifications and reminders are stored in chat memory as the bot's own messages, so the bot knows what a reply refers to. Attachments are analyzed like incoming media (in groups too) and stored as text; the voice transcript is not posted to the chat.

## DeltaChat RPC

DeltaChat access uses `github.com/chatmail/rpc-client-go/v2` behind `internal/deltachat.Client`. The bot starts `deltachat-rpc-server` via the library’s `IOTransport` (same approach as the [echobot example](https://github.com/chatmail/rpc-client-go/blob/main/examples/echobot_full/echobot.go)). Application code outside `internal/deltachat` should not import Chatmail RPC types directly.

Each bot instance runs its own RPC server subprocess and supports exactly one account.

## LLM system prompts

`ASSISTANT_BOT_LLM_PROMPTS_FILE` points to a YAML file with system prompts (required to run the bot). Top-level keys:

- `default` — fallback prompt for any task without its own key
- optional task ids: `generate_chat_reply`, `update_participant_profile`, `update_chat_topic`, `classify_message_topic` (each replaces `default` when set)

Use YAML multiline blocks (`|`) for long prompts and examples. See [`config/llm-prompts.example.yaml`](config/llm-prompts.example.yaml).

At runtime the bot appends an **instance context** block to every LLM system prompt built via `prompts.Registry`: bot names from `BOT_NAMES` and application version from the build (`VERSION` Docker build arg / `-ldflags`; local builds report `dev`). MCP and memory tool hints are appended after that block.

MCP servers and OpenRouter server tools share the MCP YAML config (`ASSISTANT_BOT_MCP_SERVERS_FILE`). When the bot generates replies with tools, per-entry `system_prompt_append` is appended to the `generate_chat_reply` system prompt from the prompts YAML file (or to `default` if `generate_chat_reply` is not set).

## LLM models

`LLM_MODEL_DEFAULT` applies to every LLM task unless a task-specific override is set. You can supply one model or a pool separated by spaces or commas (for example `model-a model-b` or `model-a,model-b`); each LLM request picks a model from the pool at random so metrics and logs can compare providers.

On failure the client retries with another random pick (possibly the same model) and exponential backoff. `LLM_RETRY_BACKOFF_MULTIPLIER` sets the backoff factor (default `2`). Reply generation (`generate_chat_reply`) uses up to 3 attempts with a 400ms base delay; background memory tasks use up to 5 attempts with a 1s base delay.

Task-specific variables (same fallback-list format):

- `LLM_MODEL_REPLY` — user-facing replies
- `LLM_MODEL_TOPIC` — topic updates and classification
- `LLM_MODEL_PROFILE` — participant profile updates
- `LLM_MODEL_VISION` — image classification (`classify_image`); default `google/gemini-2.5-flash`
- `LLM_MODEL_TRANSCRIBE` — voice transcription (`transcribe_audio`); default `google/gemini-3.8-flash`

The media models must accept image and audio input; they do not fall back to `LLM_MODEL_DEFAULT`.

Token limits: `LLM_MAX_COMPLETION_TOKENS` (fallback, default 2048) and optional per-task overrides `LLM_MAX_COMPLETION_TOKENS_REPLY`, `LLM_MAX_COMPLETION_TOKENS_TOPIC`, `LLM_MAX_COMPLETION_TOKENS_PROFILE`, `LLM_MAX_COMPLETION_TOKENS_VISION`, `LLM_MAX_COMPLETION_TOKENS_TRANSCRIBE` (see `.env.example`). Reply generation with memory/MCP tools should use the global fallback or at least ~1024 tokens; very low reply limits truncate JSON replies.

Prometheus histogram `dc_assistantbot_llm_prompt_part_bytes` records UTF-8 byte sizes per task and part: `system` (YAML task prompt), `tools` (system append from MCP and memory tools), `tools_definitions` (serialized tool definitions), `user` (initial user message).

## Images and voice messages

- **Images** (photos, stickers) are analyzed in private chats always, and in groups only when the caption names the bot or the message replies to the bot. The model classifies the picture: a text page gets a summary, an announcement gets its full text, a meme gets a joke, anything else gets a description. GIFs are ignored.
- **Voice and audio messages** are always transcribed. The bot posts the transcript as a separate message starting with `TRANSCRIPT_LABEL` (default `Voice message transcript`), quoting the original, and then replies if the message was addressed to the bot.
- Media is sent to the LLM once. Chat memory keeps only text: the caption, a marker line (`[image: <class>] <description>` or `[voice] <transcript>`), and the page summary or announcement text.
- Attachments over `MEDIA_MAX_BYTES` (default 10 MiB) are not analyzed; when addressed the bot replies with 😵. Media requests use `MEDIA_TIMEOUT_SECONDS` (default 120) instead of `HTTP_TIMEOUT_SECONDS`.
- Add the `classify_image` and `transcribe_audio` prompts and the media rules for `generate_chat_reply` from [`config/llm-prompts.example.yaml`](config/llm-prompts.example.yaml) to your prompts file.
