# take-rate-controller

A fast, deterministic controller that sets a per-transaction commission (take rate) to hit an
aggregate target, while protecting the counterparty on the unattractive transactions.

Marketplaces usually want an overall take rate, say 20%, without charging the same percentage on
every transaction. A flat rate is simple but crude: it over-taxes low-value or hard-to-serve jobs
and leaves value on the table on attractive ones. `take-rate-controller` decides each
transaction's commission inside configured bounds so that the **running effective take rate
converges on the target**, lowering or zeroing commission on low-value or low-demand transactions
to protect earnings, and taking a little more on high-demand ones.

It is a control and optimization problem, so it is built as a **control loop, not a large model**:
each decision is arithmetic plus a bounded, explainable modulation, returned in microseconds,
fully auditable, and safe for money.

> Scope note: a generic marketplace take-rate engine (rides, delivery, services). Deterministic at
> inference, with no LLM anywhere in the money path. This is the reusable engine, not a clone of
> any one platform's product.

---

## How it works

```mermaid
flowchart LR
    Req[amount, tax, segment] --> V[validate]
    V --> C[controller\ntarget vs current effective]
    C --> M[signal modulation\ndemand / supply / opportunity]
    M --> K[clamp to segment bounds]
    K --> D[decision: commission %, amount, payout]
    Done[completed txns] -. async .-> Agg[running aggregates] --> C
    D --> L[decision log]
    C -. timeout / failure .-> FB[safe fallback] --> D
```

- **Per-segment config:** a zero-commission threshold, a minimum, a maximum, and a target, held in
  memory and hot-reloadable.
- **Closed-loop control:** proportional and integral correction on the gap between the running
  effective take rate and the target, so the aggregate lands where it should over time.
- **Signal modulation:** each decision is nudged by demand, supply, and opportunity scores, down to
  protect low-value or low-demand transactions, up on high-demand ones.
- **Money-safe by construction:** minor units or decimals, never floats; commission taken on the
  amount after tax; the invariant `commission + payout == amount_after_tax` is checked; the result
  is hard-clamped so a payout can never go negative or out of bounds.
- **Deterministic fallback:** on timeout or failure, it returns the configured effective or target
  commission for that segment, clamped and logged. Every transaction always gets a valid decision.
- **Full logging:** every decision records its inputs and the reason.

---

## The parts worth reading

**Order of operations is the safety property.** Modulation happens before clamping, always. A
signal can move the rate around inside the segment's bounds; it can never move it outside them.
Clamp last, then split the money, then assert `commission + payout == amountAfterTax` before the
decision leaves the function. If that assertion fails the decision is discarded and the fallback
returns instead, because a decision that does not balance is a bug and shipping it moves real
money incorrectly.

**Integral anti-windup.** A PI controller that spends a long stretch clamped at a segment
boundary keeps accumulating error it cannot act on. Without a bound on the integral term, the
moment conditions change it discharges all at once and the rate slams to the opposite limit. The
integral is clamped, and the clamp is why convergence stays smooth after a sustained period at a
bound.

**Stale aggregates on purpose.** The controller reads a snapshot of the running effective rate
rather than taking a lock. A read that is a few transactions out of date changes a rate by a
fraction of a basis point; a lock on the hot path costs every decision. The aggregate is updated
asynchronously from completed transactions.

**No floats.** Amounts are `money.Minor` (int64 minor units), rates are `money.BasisPoints`
(int32). The split function is written so commission and payout provably sum back to the input,
with the rounding direction chosen explicitly rather than inherited from IEEE 754.

---

## Convergence demo

The repo replays a simulated transaction stream and shows the effective take rate tracking the
target, alongside protected-transaction share, fallback usage, and decision latency, the same
signals a live operations view would show. The stream is seeded, so a run is reproducible.

---

## Design targets

What the controller is built to guarantee and what the simulation measures against. These are
the specified targets, not figures from a run.

| Metric | Target |
|---|---|
| Money representation | Integer minor units and basis points; no float in the money path |
| Money invariant | `commission + payout == amountAfterTax`, asserted before returning |
| Payout floor | Never negative; commission always inside the segment's [min, max] |
| Clamping | Applied last, after modulation, so no signal can breach a bound |
| Convergence | Effective take rate tracks the segment target under a stationary stream |
| Anti-windup | Integral term bounded, so a sustained clamp does not cause overshoot |
| Determinism | Same inputs plus same controller state produce the same decision |
| Availability | Every request gets a decision; timeout or failure returns the clamped fallback |
| Auditability | Every decision logs inputs, controller state, each signal contribution, and the reason |
| Hot reload | Config swaps atomically; a reload never tears a concurrent read |

---

## Status

- [ ] Per-segment config (zero-threshold, min, max, target)
- [ ] Closed-loop controller tracking the target
- [ ] Signal-based per-transaction modulation
- [ ] Money-safe calculation with invariants and clamping
- [ ] Deterministic fallback on timeout / failure
- [ ] Decision logging
- [ ] Convergence simulation measured against the targets above

---

## Build and run

Go, in-memory config and aggregates, an HTTP decision endpoint, and a simulation CLI.

```
take-rate-controller serve
take-rate-controller simulate --target 0.20 --transactions 50000
```

## Licence

MIT.
