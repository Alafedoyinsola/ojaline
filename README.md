# OjaLine

**Call a number, say "Mama Ngozi paid five thousand", and it's on the book.**

*Oja* is Yoruba for "market". In markets across Nigeria, traders sell on credit all day and keep the record in a paper notebook. Many of them have a basic phone, not a smartphone. OjaLine lets them keep that credit book by talking: an AI voice agent on a phone number reads the book back, records credits and payments, and writes them to [Ledgerline](https://github.com/Alafedoyinsola/ledgerline), an on-chain credit book on Gno.land where each customer can confirm or dispute every entry.

> **Trader:** Mama Ngozi paid 5k.
> **OjaLine:** That is a payment of five thousand naira from Mama Ngozi, leaving twenty thousand naira. Shall I record it?
> **Trader:** Yes.
> **OjaLine:** Recording that now. All done, that has been recorded.

## How it works

```mermaid
flowchart LR
    P[Trader's phone] -- call --> T[Twilio number]
    T -- "TwiML: Connect / ConversationRelay" --> R
    subgraph S[OjaLine server, one Go binary]
      R["/relay websocket<br/>PIN, turns, barge-in"] --> A[Agent<br/>tools + write gate]
      A --> L[Ledger client<br/>gnoclient]
    end
    A <-- streamed text --> M[AI model<br/>Gemini or Claude]
    L -- "reads: vm/qeval<br/>writes: signed tx as clerk" --> G[(Ledgerline realm<br/>Gno.land)]
    T <-- speech-to-text / text-to-speech --> P
```

1. A call to the Twilio number hits `POST /twiml`, which answers with `<Connect><ConversationRelay>`. Twilio then does speech recognition and text-to-speech, and talks to OjaLine over a websocket as text.
2. The caller unlocks their shop with a 4-digit PIN, keyed or spoken.
3. Each thing the caller says becomes one agent turn. The reply streams back word by word as the model writes it, so the caller hears it start within about a second. If the caller talks over it, the reply stops (barge-in).
4. The agent has tools: `list_customers`, `recent_entries`, `propose_entry`, `propose_new_customer`, `confirm_pending`, `cancel_pending`, `end_call`.
5. Writes are signed by OjaLine's **clerk** key. The trader authorizes that key once in Ledgerline (`AuthorizeClerk`), which lets it add customers and record entries in that shop only. It can't confirm, dispute or cancel anything, the trader can revoke it at any time, and every entry it writes is marked "via clerk" on chain.

## Call from your browser

Open `/call` on the server to call OjaLine from a web page with the Twilio Voice JavaScript SDK, with no phone needed. The page asks for a 10-minute access token that can only place calls through OjaLine's TwiML App. Those calls reach the same `/twiml` webhook and ConversationRelay agent as a phone call. Next to the keypad it shows the demo shop's book, read live from the chain, so you can watch an entry land. Calls are capped at 10 minutes each, 6 per visitor per hour and 150 a day, because every call spends Twilio credit.

## Safety

- **Nothing is written without a "yes".** The agent proposes a write, reads it back, and the server holds it. `confirm_pending` is refused unless the caller has spoken since the read-back, so the model can't confirm on its own.
- **Checks before the read-back:** unknown customers, zero amounts and payments larger than what the customer owes are refused with a plain explanation, before anything is proposed. The realm enforces the same rules again on chain.
- **PIN per shop**, three tries, then the line hangs up. Caller ID alone isn't trusted.
- **Signed webhooks:** `X-Twilio-Signature` is checked on `/twiml`, and each websocket must carry a per-call token, so nobody else can reach the agent.
- **Least privilege on chain:** the server holds a clerk key, never the trader's key.
- **No double recording:** if the model fails after a write has landed, the line still tells the caller it's recorded, so they don't say it again.
- **Rate limits:** on Gemini's free tier each model is limited per minute, so a busy turn falls back to the next model.

## Understanding Nigerian callers

- **Names:** speech recognition mangles names, so lookup is forgiving: "Mama Gozi", "Mama N" and "Baba Tundey" find the right customer. It never guesses between two people. If "Ngozi" could be Mama Ngozi or Ngozi Okafor, it asks which one.
- **Pidgin:** "Mama Ngozi don pay 5k", "Baba Tunde collect two bags of rice on credit" and "Wetin she owe me?" are understood. Replies stay in clear English so everyone listening follows.
- **Amounts:** "5k", "2.5k", "fifty thousand" and "N5,000" are understood, unclear amounts are asked about, and every amount is read back before anything is written.

## Run it

Needs Go 1.27+.

```sh
go test ./...                      # unit tests (no network)
go run . -console                  # talk to the agent in your terminal, against a practice book in memory
go run . -simcall -                 # a whole phone call through the real server (TwiML, signature, PIN, barge-in), Twilio simulated
go run . -models                   # list the Gemini models your key can use
go run . -read -shop <address>     # read a live shop from the testnet
go run . -smoke <gnokey-key> -shop <address>   # live clerk writes, signed from your local gnokey keybase
```

### Choosing the AI model

| Setting | Meaning |
|---|---|
| `AI_PROVIDER` | `gemini` or `claude`. Defaults to `gemini` when only `GEMINI_API_KEY` is set. |
| `GEMINI_API_KEY`, `GEMINI_MODEL` | Gemini API key; the model is picked automatically if unset (Flash-Lite first, for its free quota). |
| `ANTHROPIC_API_KEY`, `CLAUDE_MODEL` | Claude API key; model defaults to `claude-opus-5-5`. |

### Server settings

| Setting | Meaning |
|---|---|
| `PUBLIC_URL` | The server's public https URL, e.g. `https://ojaline.fly.dev` |
| `TWILIO_AUTH_TOKEN` | Checks Twilio's webhook signatures |
| `RELAY_SECRET` | Signs per-call websocket tokens (defaults to the Twilio token) |
| `CLERK_MNEMONIC` | Recovery phrase of the clerk key (keep it in your host's secret store) |
| `LEDGER_PKG` | Ledgerline realm path (defaults to the v2 testnet deployment) |
| `GNO_RPC`, `GNO_CHAIN_ID` | Testnet RPC and chain (default `onyx-1`) |
| `TRADERS` | JSON list of `{"phone", "shop", "pin"}` for known traders |
| `DEMO_SHOP`, `DEMO_PIN` | A shop any caller can open with the demo PIN |
| `TWILIO_ACCOUNT_SID`, `TWILIO_API_KEY`, `TWILIO_API_SECRET`, `TWILIO_TWIML_APP_SID` | Turn on the browser line at `/call`: a TwiML App whose voice URL is `/twiml`, and an API key to sign short-lived access tokens |
| `VOICE_LANGUAGE`, `TTS_PROVIDER`, `TTS_VOICE` | ConversationRelay voice settings |
| `LEDGER=mem` | Use the in-memory practice book instead of the chain |

Point the Twilio number's voice webhook at `POST https://<your host>/twiml`.

## Code

| File | What's in it |
|---|---|
| `main.go` | Config, HTTP server, TwiML, signatures, console mode |
| `relay.go` | ConversationRelay websocket: setup, PIN, prompts, interrupts, streaming |
| `agent.go` | Model-neutral part: system prompt, tools, the write gate |
| `gemini.go`, `claude.go` | The streaming tool loop for each model |
| `ledger.go` | Ledgerline client (gnoclient) and an in-memory book |
| `names.go` | Forgiving customer name matching |
| `smoke.go` | Live checks against the testnet |
| `simcall.go` | A simulated phone call through the real server |

## License

MIT
