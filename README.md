# take-rate-controller

A fast, deterministic controller that sets a per-transaction commission (take rate) to hit an
aggregate target, while protecting the counterparty on the unattractive transactions. Early
scaffold.

Marketplaces usually want an overall take rate without charging the same percentage on every
transaction. A flat rate is simple but crude: it over-taxes low-value or hard-to-serve jobs and
leaves value on the table on attractive ones.

It is a control and optimization problem, so it is built as a control loop, not a large model: each
decision is arithmetic plus a bounded, explainable modulation.

```
take-rate-controller serve
take-rate-controller simulate --target 0.20 --transactions 50000
```

Go, in-memory config and aggregates, an HTTP decision endpoint, and a simulation CLI.
Money is integer minor units. No floats in the money path.
