# WEPSBot

A WhatsApp bot that captures and organizes your tasks, job roles, funds, notes, and reading list. Send it a message — it classifies, stores, and confirms. Query later to retrieve.

## Architecture

```
Your Phone ──WhatsApp──► Bot Number (separate SIM)
                              │
                     ┌────────▼────────┐
                     │  whatsmeow       │  (WhatsApp client, Go)
                     │  session: SQLite  │  (on Railway volume)
                     └────────┬────────┘
                              │ inbound messages
                     ┌────────▼────────┐
                     │  LLM Classifier  │  (OpenRouter API)
                     │  Categories:     │  anthropic/claude-3-haiku
                     │  todo, job-role, │
                     │  fund, note,     │
                     │  read-later      │
                     └────────┬────────┘
                              │ classified + structured
                     ┌────────▼────────┐
                     │  PostgreSQL      │  (Railway managed)
                     │  items table     │
                     └────────┬────────┘
                              │ query commands
                     ┌────────▼────────┐
                     │  Query Handler   │  "show todos", "search X"
                     │  → formats +     │  "done 5", "delete 5"
                     │    replies        │
                     └─────────────────┘
```

## Categories

| Category | Emoji | Example |
|----------|-------|---------|
| `todo` | ✅ | "Review Sarah's pitch deck before Friday" |
| `job-role` | 💼 | "VP Sales at Stripe — £140k + equity" |
| `fund` | 💰 | "Talisman Capital Fund III — £50M seed, 2/20" |
| `note` | 📝 | "Met John Doe at Manchester Angels event" |
| `read-later` | 📚 | "https://example.com/article-about-ai-trends" |

## WhatsApp Commands

Just send a message — it's auto-classified and saved.

**Query commands:**
- `show todos` — list your to-dos
- `show funds` — list fund entries
- `show notes` — list notes
- `show jobs` — list job roles
- `show read later` — reading list
- `show all` — everything recent
- `search keyword` — search all items

**Manage items:**
- `done 5` — mark item #5 complete
- `delete 5` — delete item #5
- `help` — show all commands

## Environment Variables

| Variable | Required | Default | Description |
|----------|----------|---------|-------------|
| `API_KEY` | No | — | Auth key for HTTP API endpoints |
| `DATABASE_URL` | **Yes** | — | PostgreSQL connection string (from Railway Postgres) |
| `LLM_API_KEY` | No | — | OpenRouter API key for message classification |
| `LLM_BASE_URL` | No | `https://openrouter.ai/api/v1` | LLM API base URL |
| `LLM_MODEL` | No | `anthropic/claude-3-haiku` | Model for classification |
| `ALLOWED_SENDERS` | No | — | Comma-separated phone numbers (e.g. `447875538735`) |
| `DATA_DIR` | No | `/data` | whatsmeow session storage path |
| `PORT` | No | `8080` | HTTP server port (set by Railway) |

## HTTP API

| Endpoint | Auth | Description |
|----------|------|-------------|
| `GET /health` | No | Health check |
| `GET /qr` | No | Current QR code for pairing |
| `GET /status` | No | WhatsApp connection status |
| `GET /api/items` | Yes | List items (`?category=todo` or `?q=search`) |

## Deployment (Railway)

1. **Push to GitHub:**
   ```bash
   git init && git add -A && git commit -m "initial commit"
   gh repo create wepsbot --public --source . --push
   ```

2. **Create Railway project** with:
   - PostgreSQL database service
   - WEPSBot service (from GitHub repo)
   - Volume mounted at `/data` (for whatsmeow session)

3. **Set environment variables:**
   - `DATABASE_URL` — from Railway Postgres
   - `LLM_API_KEY` — OpenRouter key
   - `ALLOWED_SENDERS` — your phone number (e.g. `447875538735`)
   - `API_KEY` — for HTTP API auth

4. **Pair WhatsApp:**
   - Visit `https://wepsbot.xxx.up.railway.app/qr`
   - Scan QR with WhatsApp on your **new bot SIM**
   - Status at `/status`

## Tech Stack

- **Go** — single binary, whatsmeow WhatsApp client
- **PostgreSQL** — content storage (Railway managed)
- **SQLite** — whatsmeow session (on Railway volume)
- **OpenRouter** — LLM classification (any OpenAI-compatible model)
- **Railway** — hosting + Postgres + volume
