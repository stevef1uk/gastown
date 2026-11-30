# Freeride with Gas Town

This guide explains how to use the [Freeride](https://github.com/stevef1uk/freeride) proxy as the LLM backend for Gas Town's orchestrated `gt-agent` roles, and how to configure/check models.

## Architecture

```text
Gas Town (orchestrator/roles)
        │
        │ NATS (session_transport=nats)
        ▼
   gt-agent (headless)
        │
        │ OPENAI-compatible LLM_ENDPOINT
        ▼
Freeride proxy (:11434)
        │
        ├─ Gemini direct (GEMINI_API_KEY)
        ├─ Cloudflare direct (CLOUDFLARE_* )
        ├─ Groq/Cerebras/NVIDIA/OpenRouter/Ollama Cloud
        └─ optional localOpenAI fallback (--allow-local-openai)
```

- **Gas Town** owns workflow/state, prompts, templates, and role execution.
- **Freeride** owns provider routing, key management, cooldowns/fallbacks, and model aliasing/policy.

## Prerequisites

- Gas Town installed (`gt`, `gt-agent`) and a town (`~/gt`).
- Freeride repo cloned (with Gas Town submodule as appropriate) and built.
- Docker/NATS and Dolt for normal Gas Town operation.
- Provider API keys for the models you route to.

## 1. Configure Freeride

In the Freeride repo root:

```bash
cp .env.template .env
# edit .env
```

Common keys:

```env
GEMINI_API_KEY=...
OPENROUTER_API_KEY=...
NVIDIA_API_KEY=...
CEREBRAS_API_KEY=...
GROQ_API_KEY=...
CLOUDFLARE_ACCOUNT_ID=...
CLOUDFLARE_API_TOKEN=...
OLLAMA_API_KEY=...
```

Start Freeride from the directory containing `.env`:

```bash
# stop local Ollama first if it uses :11434
./freeride --debug > freeride_live.log 2>&1 &
curl -s http://localhost:11434/v1/models | head
```

Useful flags:

| Flag | Purpose |
|------|---------|
| `--debug` | Verbose routing/logging |
| `--allow-paid` | Allow paid fallback when free/capable routes are exhausted |
| `--allow-local-openai` | Enable `localOpenAI` fallback after capable cloud; applies weak-cloud blocking policy from `models.yaml` |
| `--allow-ide` | Enable IDE bridge models as last resort |
| `--check-models` | Verify configured model IDs against provider catalogs |

## 2. Configure Gas Town to Use Freeride

In town settings (`~/gt/settings/config.json`), use NATS transport and point `gt-agent` profiles at Freeride:

```json
{
  "type": "town-settings",
  "version": 1,
  "session_transport": "nats",
  "default_agent": "gt-agent-local",
  "role_agents": {
    "polecat": "gt-agent-gemini",
    "mayor": "gt-agent-local",
    "deacon": "gt-agent-local",
    "witness": "gt-agent-local",
    "refinery": "gt-agent-local",
    "crew": "opencode"
  },
  "agents": {
    "gt-agent-local": {
      "command": "/home/YOURNAME/.local/bin/gt-agent",
      "args": [],
      "env": {
        "LLM_ENDPOINT": "http://localhost:11434/v1/chat/completions",
        "LLM_MODEL": "meta/llama-3.2-11b-vision-instruct"
      }
    },
    "gt-agent-gemini": {
      "command": "/home/YOURNAME/.local/bin/gt-agent",
      "args": [],
      "env": {
        "LLM_ENDPOINT": "http://localhost:11434/v1/chat/completions",
        "LLM_MODEL": "google/gemini-3.5-flash"
      }
    }
  }
}
```

Notes:
- `LLM_ENDPOINT` should point to Freeride's OpenAI-compatible chat endpoint.
- `LLM_MODEL` is the model ID requested by `gt-agent`; Freeride may route/fallback based on `models.yaml` and role/model policy.
- Keep provider keys in Freeride `.env`, not Gas Town settings.

## 3. Freeride Model Configuration (`models.yaml`)

Freeride routing policy is config-driven in `models.yaml`. Key areas:

| Area | Purpose |
|------|---------|
| `geminiModels` / `cloudflareModels` / Groq/Cerebras/NVIDIA/OpenRouter lists | Provider/model catalogs and direct routes |
| `rolePrepend` / `rolePrependBeforeOriginal` | Per-role preferred/fallback candidates |
| `localOpenAI` | Optional local llama-server backend (used only with `--allow-local-openai`, after capable cloud by default) |
| `blockSmallCloudWhenLocalGPU` | Avoid weak small-cloud fallback when local GPU mode is enabled |
| `excludeModels`, `compatModels`, score/classification settings | Safety/routing/compat behavior |

Freeride hot-reloads `models.yaml` changes (no restart required for most config fields). CLI flags, `.env`, and port changes require restart.

## 4. Check Configured Models Still Exist

Providers retire/rename models. Use Freeride's model doctor:

```bash
# report missing/retired IDs
./freeride -check-models

# also send tiny live probe
./freeride -check-models -probe-models

# propose fixes and prompt for approval (backs up models.yaml)
./freeride -check-models -apply-models

# non-interactive apply
./freeride -check-models -apply-models -yes
```

Recommendations:
- Run `-check-models` after changing `models.yaml` or when you see 404/429 fallback bursts.
- Keep `models.yaml` under version control or retain backups created by `-apply-models`.
- After applying fixes, restart/reload as needed and verify with `/v1/models` and a test request.

## 5. Gas Town Role-to-Model Defaults

Gas Town may ship default Freeride agent/model mappings in `gastown/freeride_models.json` (used by install/default config paths). Override with `FREERIDE_MODELS_CONFIG` if supported by your build/workflow. Review actual town `settings/config.json` for the effective role-to-agent mapping.

## 6. Verification

```bash
# Freeride up
curl -s http://localhost:11434/v1/models | jq -r '.data[].id' | head

# Gas Town up
cd ~/gt
gt up
gt orchestrator status
gt status -v

# Watch Freeride routing
tail -f /path/to/freeride_live.log | grep -E "Attempting|succeeded|ERROR|cooldown"
```

## 7. Troubleshooting

| Symptom | Likely cause | Fix |
|---------|--------------|-----|
| `gt-agent` gets connection refused | Freeride not running / wrong port | Start Freeride on `:11434`; check `LLM_ENDPOINT` |
| 401/403 from provider | Missing/invalid API key in Freeride `.env` | Fix `.env`, restart Freeride |
| 404 model not found | Model retired/renamed | Run `./freeride -check-models`; update `models.yaml` |
| 429/rate limits | Provider quota exhaustion | Let cooldown/fallback work; add providers/keys; consider `--allow-paid` if acceptable |
| All models in cooldown / 503 | No healthy route | Check `freeride_live.log`, provider status, keys, `cooldowns.json` |
| Local Ollama conflict | Ollama also on `:11434` | Stop Ollama or move one service |
| Wrong model used for role | `role_agents` / `LLM_MODEL` / `rolePrepend` mismatch | Check Gas Town `settings/config.json` and Freeride `models.yaml` |

## Related Docs

- [Orchestrator concept](../concepts/orchestrator.md)
- [Orchestration software engineering](orchestration-software-engineering.md)
- [Town orchestrator assets](../../internal/orchestrator/town/README.md)
- Freeride README: https://github.com/stevef1uk/freeride
