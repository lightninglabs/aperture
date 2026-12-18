# Metered pricing: meterd, L402, and MPP

Aperture can sell requests one at a time, or it can sell a prepaid bundle of
usage and draw it down as requests flow. This document describes the second
mode: what the meter is, how a bundle lives and dies, and how each of the three
credential schemes settles its requests against it: L402, and the charge and
session intents of the Payment HTTP Authentication Scheme (MPP). It closes with what changes when responses stream.

The running example throughout is the deployment this design came from: an
OpenAI-compatible inference endpoint where a buyer pays 2,000 satoshis for a
bundle of 1,000,000 model tokens, then spends that bundle a few dozen tokens at
a time, one chat completion per request.

## The shape of the problem

A fixed price per request is the wrong unit for inference. One request costs
the seller a few dozen upstream tokens, the next costs four thousand, and the
seller only learns which after the response has been served. Pricing every
request at the worst case overcharges nearly everyone; pricing at the average
invites abuse.

Metering splits the problem in two. The *payment* happens once, up front, for a
bundle of usage at a known price. The *accounting* happens per request, after
the fact, from the usage the upstream actually reported. The credential the
buyer paid for stops being a ticket for one request and becomes the key to a
balance.

## The pieces

Three processes cooperate, joined by one gRPC surface:

- **Aperture** terminates the payment protocols, proxies requests to the
  backend, and observes responses. It holds no pricing or balance state of its
  own.
- **A price server** implements the `pricesrpc` service. It quotes prices,
  books bundles, admits or refuses requests against their balances, and debits
  reported usage. Aperture is configured to consult it per service via
  `dynamicprice` in the service stanza; setting `metered: true` there is what
  turns on the per-request flow described below.
- **meterd** is the reference price server that ships in this repository. It
  keeps its bundles in a JSON state file and its rates in static config, which
  is enough for development and small deployments. Production deployments
  embed the same `meterd.Server` behind their own storage and rate source: the
  `Store` and `RateSource` interfaces are the two seams, so a durable
  implementation replaces the state file with a database and the static rates
  with a live price feed without touching the protocol logic.

  The `Store` interface is not frozen. As of v0.6.1, `Store.Authorize` takes
  the reservation estimate and returns an `Authorization` (remaining balance,
  available balance, and whether the request was admitted) instead of the
  available balance alone, and a store must apply `AdmitReservation` under its
  own lock. An embedder's store has to be updated to the new signature when it
  moves to this release; the build fails until it is.

The `pricesrpc` calls, in the order a bundle meets them:

| RPC | Who calls it, when | What it does |
|---|---|---|
| `GetPrice` | Aperture, before minting a 402 | Quotes the bundle price for this request's model |
| `ChallengeMinted` | Aperture, as the 402 is minted | Books a bundle under the challenge's token ID |
| `AuthorizeRequest` | Aperture, per authenticated request | Admits or refuses against the balance; reserves an estimate |
| `ReportUsage` | Aperture, when the response finishes | Debits actual usage; releases the reservation |
| `QuoteSession` / `SettleSession` | Aperture, for MPP sessions only | Session accounting; described in its own section below |

A price server rejects a request it cannot price, such as one naming a model
it does not sell, with `InvalidArgument`. Aperture answers the client with
`400 invalid request: <message>`, so that message is shown to buyers and must
name only what the client sent. Any other error is a `500` with a generic
message. meterd follows this: a `RateSource` reports a model it does not price
by wrapping `meterd.ErrUnknownModel`, and any other rate source error is logged
and answered as an internal failure.

## The life of a bundle

A bundle is born when a 402 is minted, not when it is paid. `GetPrice` reads
the request body, resolves the model, and quotes the bundle: at the blended
rate of (input + output) / 2 millisatoshis per token, 1,000,000 tokens of a
model priced at 1 and 2 msat comes to 1,500 sats. `ChallengeMinted` then books
that bundle under the challenge's token ID, so that when the payment arrives
there is already a balance for the credential to unlock. A booking whose
challenge is never paid expires quietly after ten minutes; booking is cheap,
and most 402s are minted for buyers who already hold a credential and simply
retried too late.

From then on, every authenticated request runs the same loop:

1. `AuthorizeRequest` *reserves* the request's `max_tokens` (or
   `estimatedtokens`, default 4,096) plus one token per byte of request body
   for the prompt, which the upstream bills regardless of `max_tokens`. The
   body size is the declared `Content-Length`, so the prefix aperture
   forwards cannot shrink it; a cut body with no declared length reserves the
   whole bundle. The reservation is a hold, not a charge. Alongside it the
   server returns a *settle estimate*, the same completion part plus one
   prompt token per four body bytes, capped at the reservation; with the body
   size unknown it is the reservation, since the unseen bytes could be any
   size. Aperture echoes both in the usage report.
2. The request proxies to the backend, and aperture wraps the response body so
   the final bytes are captured as they pass. Nothing is buffered and nothing
   is rewritten; the wrapper keeps a bounded tail (16 KiB by default,
   `usagetailbytes` to change it) of what flowed.
3. When the body finishes, `ReportUsage` carries that tail to the price
   server. The server extracts the usage object the upstream reported, debits
   the true token count, and releases the exact reservation. When the
   prompt/completion split is known, the debit is weighted by direction, so an
   all-output workload pays the output rate rather than hiding behind the
   blend. The division rounds up: the msat value drawn from the bundle always
   covers the msat value served. Aperture makes the first report attempt
   before the response ends, so a buyer that sends its next request as soon
   as the previous one finishes finds that reservation already released;
   only retries of a failed report run in the background.

A usage report can be lost (aperture gives up retrying, or restarts mid
request), which would hold its reservation until meterd restarts. So a
reservation is dropped after `reservationttl` (default 30 minutes, negative to
disable).

A request is admitted only if the balance left after in-flight reservations
covers its whole reservation, or if nothing else is in flight and any balance
is left, so the last few tokens are not stranded. That lone request may cost
more than what is left; its debit retires the bundle.

The reservation only bounds a request's cost when it has a `max_tokens` the
price server can read. Aperture does not add one, so a request without one, or
with one past the forwarded prefix, can use more than it reserved. What keeps
such a request honest is the usage object, which aperture asks streams for
(see Streaming below).

When a bundle is spent, `AuthorizeRequest` refuses the request with the price
of the next bundle and aperture mints a fresh 402. If the bundle still has a
balance but in-flight reservations leave too little for this request, it sets
`retry_later` instead, and aperture answers 429 with `Retry-After`, so the
buyer does not pay for a new bundle while the current one is funded.
Exhaustion, not any property of the credential, is what ends a bundle's life.

The retry signal depends on the store dropping leaked reservations, since a
reservation that never clears would leave the buyer retrying forever. The
built-in JSON store reports this from `reservationttl`, so a negative value
keeps the 402. A daemon that embeds meterd with its own `Store` keeps the 402
unless that store implements `ReservationExpirer` and returns true from
`ReservationsExpire`.

A store can also keep a per-request ledger by implementing `UsageLedger`, for
example to give buyers signed usage receipts. The server then does two more
things. On every admitted request it calls `RecordPayment` with the token and
the payment hash of the credential that authorized it, read from the same
header aperture authenticated (any of the three L402 forms, or the MPP
credential, whose token ID is the payment hash). A denied request binds
nothing, and a credential form it cannot read is logged as a warning. On every
usage report it calls `DebitUsage` instead of `Debit`, with a `UsageRecord`
that says how the debit was determined: `split` (with the rates a weighted
debit used, so the debit can be recomputed), `total`, `estimate` (with the
reserved and settle estimates), or `none` for a response that debited nothing.
`DebitUsage` must debit exactly what `Debit` would, commit the debit and the
record together because aperture retries a failed report, and debit a token
whose payment it never saw.

One consequence deserves emphasis: the credential and the balance are separate
things joined by a key. Everything below is about what that key is for each
scheme, because the key is where the schemes differ.

## How L402 requests are metered

An L402 credential is a macaroon plus the preimage of the invoice the buyer
paid. The macaroon's identifier embeds a random token ID, and that ID is the
metering key: `ChallengeMinted` reads it out of the freshly minted challenge
macaroon, and every later request's ID is read back out of the credential the
buyer presents.

The buyer may present that credential three ways, and metering accepts all
three, because the authenticator does: the `Authorization: L402` header
carrying macaroon and preimage separately, or a hex macaroon with the preimage
as a caveat in either the `Macaroon` or `Grpc-Metadata-Macaroon` header. A
form the authenticator accepts but the meter did not see would be unlimited
free service, so the two lists are deliberately the same list.

Replaying an L402 credential is not an attack here; it is the product. The
buyer pays once, then presents the same macaroon and preimage on every request
until the bundle refuses. A malformed credential on a metered service is
refused outright rather than passed through unmetered, for the same reason the
header lists match: on a metered service, "not metered" and "free" are the
same word.

## How MPP charge requests are metered

The Payment HTTP Authentication Scheme (MPP) arrives alongside L402 when
aperture runs with `--authenticator.enablempp`: the same 402 then carries an
LSAT offer, an L402 offer, and a Payment offer, and the buyer chooses a door.
The Payment charge offer mints its own invoice, distinct from the L402
offer's, which raises the question the L402 section never had to ask: what key
joins this door to a bundle?

The answer is the payment hash. The charge offer's request object carries the
invoice and its payment hash; `ChallengeMinted` books a second bundle for the
same 402, keyed by that hash. At request time the key is derived from the
credential itself: the payload's preimage hashes to exactly the payment hash
of the invoice it settled, so the proof of payment and the bundle key are the
same 32 bytes. Nothing needs to be looked up and nothing needs to be trusted
from the echoed challenge; the preimage was already verified by the
authenticator before metering runs.

Each 402 therefore books two bundles, one per door, at the same price.
Whichever offer the buyer pays is the bundle that gets drawn down; the sibling
booking is never activated and expires with the other unpaid bookings.

Charge credentials on a metered service are also re-presentable, which is a
deliberate departure from the scheme's default. The Payment spec treats a
charge as buying one request, and on unmetered services aperture enforces
exactly that: a consumed charge stays consumed. On a metered service that rule
would strand the bundle, since the buyer paid for a million tokens and could
present the credential once. So the single-use rule yields to the same rule
L402 lives by: the credential stays presentable, the bundle draw-down is the
spend, and the pricer refusing an exhausted bundle is what retires the
credential. The consumption record is still written on first use, so the audit
trail survives the policy.

A charge credential is not service-bound the way an L402 macaroon is (the
macaroon carries a service caveat; the Payment challenge HMAC covers realm,
method, intent, request, and expiry, but no service name). Model mismatch
still refuses cross-model use, and the buyer can never spend more than the one
balance they paid for, so the exposure is attribution across same-model
metered services rather than overspend. Binding the service into the
challenge's `opaque` parameter, which the HMAC covers and the client must echo
verbatim, is the natural tightening when a deployment needs it.

## How MPP sessions are metered

Sessions are the third door, enabled with `--authenticator.enablesessions`,
and they run on different accounting because they solve a different problem: a
charge pays per request and a bundle pays per model, but a session holds a
*deposit* that many requests draw against, with a refund of whatever is left
when the buyer closes it.

The division of labor is inverted from the bundle flow. Aperture's session
store owns the balance: the deposit credited at open, the deduction per
bearer request, the top-up credits, the refund at close. The price server
is consulted twice per request rather than asked to keep state:

- `QuoteSession` prices the most one request can cost, and aperture holds
  at least that quote from the session balance before it forwards the bearer
  (a request riding the open session, presenting its ID and deposit preimage
  rather than a fresh payment). The quote counts one prompt token per
  `promptbytespertoken` bytes of body at the full input rate, plus
  `max_tokens` (or `estimatedtokens` when the request sets none) for each of
  its `n` choices at the output rate. A quote has to be a maximum because the
  deposit is all a session holds: a shortfall found after the response can
  only come out of what is left of it.
- `SettleSession` runs when the response finishes, with the same captured
  tail the bundle flow uses. The price server recomputes the true cost from
  the reported usage, and aperture gives back what the request did not use,
  so the session ends up debited for what was actually served. A cost above
  the hold, from an input the quote did not see, is only collected out of
  what is free of the deposit when it settles.

The bearer credential pays the amount of the challenge it echoes, which is
not a price for the request it is sent with. So aperture quotes every bearer
request itself, from the fields its cost depends on (`model`, `max_tokens`,
`max_completion_tokens`, `max_output_tokens` and `n`) read from the whole
body, whatever its `Content-Type`, and charges the session whatever the
quote exceeds the challenge. If the balance cannot cover that, the request gets its
charge back and a 402 with the `insufficient-balance` problem and a fresh
session challenge that quotes the request, to top up with. A price server
without the session RPCs is asked its `GetPrice` for the request instead.

Aperture reads a session request body up to 4 MiB, and a larger one gets a
413. A JSON body gets a 400 if it repeats a field, names a cost field with
other letter case, sets a limit that is not a whole number of at least 1, or
uses a field that multiplies the cost the quote does not count (`best_of`
above 1, `n_predict`, or a `prompt` array with more than one prompt), since
the backend could generate more than was priced. llama.cpp's `n_cmpl` is
priced as `n`. A body that is not a JSON object, or is a form, is passed to
the price server without fields, and meterd refuses it with a 400. A
content-encoded body gets a 415.

The backend must not generate more than the quote covers. So before
forwarding a session request, aperture sets the output limit it was charged
for in the field the backend reads on that path. That limit is the largest
one the body sets, or else meterd's `estimatedtokens`, which is then a hard
limit on the output, reasoning included. The field is `max_output_tokens` on
`/responses`, `max_tokens` on `/messages` and `/completions`, and on
`/chat/completions` the one the service's `dynamicprice.outputlimitfield`
names:

- `max_completion_tokens`, the default, suits OpenAI (including its reasoning
  models), vLLM and current llama.cpp. A body that sets `max_tokens` instead
  keeps it, since these backends read that field too, apart from the
  reasoning models, which refuse it.
- `max_tokens` suits a backend that reads only that field, such as Ollama or
  an older llama.cpp build. OpenAI's reasoning models refuse it.

A backend that reads neither field gets no limit, and neither does a request
to any other path, so expose only these paths on a session service. A limit
the body already sets in a field the backend reads is left as it is. A price
server without the session RPCs quotes no limit, so a request that sets none
is forwarded without one.

The quote bounds the prompt by the body's size, so a session request can only
use inputs the body holds. A body that refers to an input the backend fetches
or looks up itself gets a 400: a URL other than a `data:` URL under a `url` or
`*_url` field (a remote image, audio, video or file, or an MCP server), a
`file_id`, or a top-level `previous_response_id` or `conversation`. So does a
body that asks for output the output limit does not bound: a top-level
`context_management` or a `compaction_trigger` input item, which have the
backend summarize the conversation in a generation of its own, and a
top-level `prediction`, whose rejected tokens are billed as output. Only
expose paths whose request bodies the quote understands, which are the
OpenAI-compatible ones. A native API that nests its limits, such as Ollama's
`options.num_predict`, is not priced correctly.

The prompt size bounds only text, so a session request body may hold only
text input. Besides the fields above, it may set the text input fields
(`messages`, `input`, `prompt`, `system`, `instructions` and `suffix`), the
client tools in `tools`, and a fixed list of sampling, format and bookkeeping
fields such as `temperature`, `stop`, `response_format` or `metadata`. Any
other top-level field gets a 400 unless it is null, such as `chat_template`,
`prompt_embeds` or `web_search_options`. Only the `auto`, `default`, `flex`
and `standard_only` values of `service_tier` are accepted.
`chat_template_kwargs` is accepted with boolean values only, at most 8, under
names that do not choose the template or what it renders, such as
`enable_thinking`. The quote does not count the text the template adds for
those switches, as with the rest of the template's text (see below). In the
input fields:

- A message or input item is a message, a function or custom tool call, or
  its output. An item with no type must have a `role` and no `id`. Other
  items, such as an `item_reference`, typed or not, or a `reasoning` item,
  and fields a message does not need, such as `audio` or `images`, get a 400.
- Content is a string or a list of text parts: `text`, `input_text`,
  `output_text`, `refusal`, and the Messages API `tool_use`, `tool_result`
  and `thinking`. Images, audio, video and files get a 400, even inline,
  since they cost tokens by their size in pixels or seconds, not bytes. So
  does a part with no type or with a field text does not use.
- `prompt` is a string, or a list of strings and token IDs.
- A tool is a `function` or `custom` tool, or a Messages API tool with no
  type and a `name`, and sets only the fields of its kind. A `custom` tool
  may set `name`, `description`, `format`, `input_schema`, `cache_control`
  and `strict`, or a Chat Completions `custom` object with `name`,
  `description` and `format`. A hosted tool, such as file search, web search
  or code interpreter, gets a 400.
- Text that holds a markdown image with no alt text, `![](`, gets a 400, also
  when it is split across the text parts of one content list, since some
  backends fetch such an image out of the prompt.

A field set to null is left alone, in an item, part or tool as at the top
level. The list fails closed: a field or part type a backend adds later is
refused until aperture lists it. The quote does not count text the backend
adds itself, such as its chat template's, including what the
`chat_template_kwargs` switches turn on.

Upgrade meterd before aperture. An aperture with the hold in front of an
older meterd gets quotes that are not a maximum.

A request that is charged but never served gets its charge back: one the
rate limiter refuses after the session authenticator charged it, and one
aperture answers with 502 because the backend failed or did not answer within
the write timeout. A client that hangs up before the response keeps the charge,
as it would with any other payment, since the backend may already have done the
work.

If aperture cannot look up the charge of a bearer request it accepted, for
example because the database is unavailable, it answers 503 and does not
forward the request, since a request served with no record of its charge could
never be settled. The charge is not given back then, as that needs the same
database.

A close waits for the session's requests in flight before it works out the
refund, since a settlement that lands after the close would not count. It ends
those requests, refuses new ones, and waits up to 5 seconds for their
settlements. A request the close ends keeps its charge, as one whose client
hangs up does, unless it is an HTTP/2 request that had already run for the
write timeout, which gets its charge back as one the backend was too slow to
answer. The count is kept in memory, so with several aperture instances
in front of one database, a close only waits for the requests its own instance
serves.

When the tail has no parseable usage, the session settles at what it was
charged rather than at zero. That conservative fallback predates the streaming
work and is the model the bundle path now follows for an abandoned or completed
stream that reports no usage. Unlike a session, a bundle is not charged for a
complete JSON body without usage.

## Streaming

Streamed responses change nothing about the protocol and two things about the
mechanics.

The first is where the usage lives. A JSON response carries its usage object
in the body; an SSE stream carries it in the final data chunk, when the request
asked for it with `stream_options: {"include_usage": true}`, and some
upstreams also report running totals on every chunk. OpenAI-style clients leave
that option out by default, so aperture adds it on a metered service, and on
an MPP session bearer request to a dynamic-price service: a JSON
request body with `"stream": true` that does not set `include_usage` gets
`include_usage: true` spliced in, with the rest of the body byte for byte as
sent and `Content-Length` updated to match. Aperture does this before asking
the price server to authorize a metered request, and before capturing a
session request for its settlement, so the price server sizes the body the
backend receives. A client that sets `include_usage` explicitly, even to
`false`, is left alone, and so are non-JSON, content-encoded and non-streaming
requests, and bodies over 4 MiB. Any JSON body aperture reads in full this way
is forwarded with a `Content-Length`, so a chunked upload is sized from its
real length, which on a metered service keeps it from reserving, and settling
at, the whole bundle. A session request whose JSON body fails to read at this
step is answered with 400, and its charge goes back to the session.
The captured tail is
parsed accordingly: the extractor walks the `data:` lines, takes the last
usage-bearing chunk, and falls back to brace-matching a usage object out of a
tail that got truncated mid-line. Aperture also strips the client's
`Accept-Encoding` on metered requests so the observed tail is plaintext; a
gzip tail would parse as nothing, and nothing would be billed. If a provider's
final chunk can exceed 16 KiB (large tool-call arguments stacked on top of the
usage object), raise `usagetailbytes`.

The second is what happens when nobody waits for that final chunk. A client
that disconnects mid-generation takes the usage object with it: the upstream
already produced (and billed the seller for) every token up to the
disconnect, and the tail holds content chunks with no usage. Those responses,
incomplete but successful and non-empty, settle at the settle estimate: the
completion ceiling the request named plus a realistic prompt figure. The
reservation's one token per byte prompt bound is kept for admission only,
since it overstates a text prompt about fourfold and would make walking away
from a large prompt cost several times what it should. A response with no
bytes still costs nothing, and a report that does not echo a settle estimate
settles at the reservation. Upstreams that report running totals per chunk
sidestep the whole question, since even an abandoned tail then carries a
parseable count and the exact partial usage is billed.

A completed stream without usage also settles at the settle estimate. With
aperture asking for usage this is what a buyer gets by setting
`include_usage: false`, sending a body aperture does not edit, or using an
upstream that ignores the option. Such a stream is billed its `max_tokens`
(or the 4,096-token `estimatedtokens` default) however long it ran, so a buyer
who opts out of usage and names no `max_tokens` pays the default for any
length. Aperture honors the opt-out rather than change the shape of a stream
the client asked for; an operator who sees this used against them can raise
`estimatedtokens`. A stream ending in an error event costs nothing, and only
server-sent event streams are recognized.

A complete JSON body without usage still costs nothing, with a warning:
upstreams always report usage on a non-streaming generation, so it is a call
like `GET /v1/models` that serves no tokens.

One operator note belongs with this: aperture applies its configured
`writetimeout` to proxied responses as a rolling window rather than a single
absolute deadline, pushing the connection's write deadline forward on each
write and refusing the extension once the gap between writes exceeds the
window. A streamed generation therefore lives as long as it keeps flowing and
dies when it stalls. Size `writetimeout` to the worst-case gap between
chunks, not to total stream duration: a reasoning model that thinks silently
for longer than the window is indistinguishable from a stall and is cut off.

## Configuration quick reference

On the aperture side, per service:

```yaml
services:
  - name: "inference"
    # ...
    dynamicprice:
      enabled: true
      grpcaddress: "127.0.0.1:10025"
      insecure: true
      metered: true
```

and globally, the knobs streaming cares about: `writetimeout` (the rolling
idle window described above) and the authenticator flags `enablempp` and
`enablesessions` for the Payment doors.

On the meterd side: `bundletokens` (bundle size), `estimatedtokens` (the
completion part of the reservation, of a session quote, and of the settle
estimate for a stream without usage, when a request names no `max_tokens`;
on a session request it is also the output limit aperture sets),
`promptbytespertoken` (body bytes per prompt token in the reservation and in a
session quote, default 1; does not bound images), `reservationttl` (how long a reservation is
held before it is presumed leaked),
`usagetailbytes` (tail capture, up to 1 MiB), and the per-model rates.

Rates can be set with `inputmsatpertoken` / `outputmsatpertoken`, in whole
millisatoshis per token. For cheaper models, `inputmsatperthousandtokens` /
`outputmsatperthousandtokens` instead set the price of 1,000 tokens and allow
fractions of a msat per token. A positive per-thousand rate takes precedence
over the corresponding legacy per-token field. For example:

```yaml
models:
  inexpensive-model:
    inputmsatperthousandtokens: 213
    outputmsatperthousandtokens: 427
    cachedinputpermille: 100
```

`cachedinputpermille` prices tokens reported in OpenAI's
`usage.prompt_tokens_details.cached_tokens` field as a fraction of the input
rate: 100 means one tenth, and 1000 means full price. Zero or an omitted field
also means full price, preserving the behavior of existing configurations.
Cached tokens are included in `prompt_tokens`, not added to it, and a malformed
cached count is clamped to the prompt count. Both bundle debits and session
settlements apply the discount. Arithmetic retains the fractional rate until
the final bundle-token or satoshi result; those results still round against the
buyer.

`meterd --help` carries the full list, and `sample-conf.yaml` shows the service
stanza in context.
