# SuperCool Finances — Ledger Service

A Go service: manage customer account balances safely under concurrency, with data consistency and auditability as first-class concerns.

## Why I made the choices I made

After reading this part of the problem:

> "Remember this is a critical service in a financial context; think about what you have to do to ensure safe concurrency, security, data consistency, etc."
>
> "Use whatever tech stack you want, but ideally Python, TypeScript or GoLang."

Of the three languages offered, Go was the clearest fit. Its concurrency primitives are strong, and its standard library covers HTTP, SQL, and testing without any third party frameworks, which matters given recent supply chain attacks like the "axios" incident in 2026. Deployment is also easy: Go produces a single static binary that drops cleanly into a container.

- **Safe concurrency:** goroutines, channels, and "sync" primitives in the stdlib.
- **Security:** minimal dependency surface — Only two runtime deps (pgx, uuid) plus testcontainers-go for integration tests.
- **Data consistency:** after some research I went with a "double-entry ledger" with immutable entries, where balances are derived rather than stored — this is how the biggest fintechs model money. Combined with "Stripe-style idempotency keys" so retried API calls return the same response, and "Postgres" for ACID guarantees.

Then, after reading this:

> "This is a cloud native application, however, you don't need to deploy it to the cloud, just consider how it would be deployed to any cloud (e.g. AWS) and provide an explanation on that; Do however, try to include some sort of IaaC for your project;"

Since I recently got my AWS SAA-C03 cert, I used that knowledge to write a Terraform file outlining how I would set up the infrastructure in production: ECS Fargate on Graviton (ARM64 processors) since it costs less and performs better, an ALB with a WAF in front of it in a public subnet, and Aurora Serverless v2 Postgres in private subnets, and CloudWatch for logs and metrics (with optional archival to S3 for auditing).

For this part:

> "For the service, it is advised to build a Microservice, however, you may choose a different architecture style if you thing that would be better; be sure to explain why you chose the particular style you are using…"

I went with a "modular monolith" one Go binary, one Postgres. Since, microservices solve an organizational problem: letting different teams own and scale different services independently. I don't have that problem here, and splitting would just add latency, partial failure handling, and operational burden for no real gain. I did keep it "microservice-shaped" behind a clean "Store" interface and a thin HTTP layer, so anything can be extracted later without a rewrite.

For this:

> "You can use AI; if you decide to use AI, it is advised that you tell the AI what to do instead of asking it how you should think; also, you must provide each and every prompt you used along with every response"

Claude (Opus 4.7) was used for design review, boilerplate, and test brainstorming. The design went through two rounds of AI-driven review; earlier versions had weaknesses, and every prompt and response is logged verbatim in `**PROMPTS.md`**. All architectural decisions were mine.  
  
What I'd add with more time:  
- Multi-currency support with FX. i designed the sketch for this in [design.md](http://design.md) §13.  
  
Every decision is explained in `**DESIGN.md`**. Start there for the why.

## Repository layout

```
.
├── cmd/api/main.go                 # entrypoint: env-driven config, graceful shutdown
├── internal/
│   ├── money/                      # int64 minor-unit Money value type
│   ├── ledger/                     # domain: accounts, entries, transfers, Service, Store interface
│   ├── idempotency/                # canonical-JSON + key validation
│   ├── metrics/                    # stdlib-only Prometheus text emitter
│   ├── http/                       # handlers, middleware, routing — thin, no business logic
│   └── storage/
│       ├── memory/                 # in-memory Store; default when DATABASE_URL is unset
│       ├── postgres/               # pgx-backed Store (integration-tagged tests)
│       └── storagetest/            # shared conformance suite run against both backends
├── migrations/                     # 0001 schema, 0002 system-account seed
├── infra/terraform/                # (empty — design described; not implemented)
├── DESIGN.md                       # the full design doc — read this
├── PROMPTS.md                      # every AI prompt + response, per exercise rules
└── FOLLOWUPS.md                    # historical log of tracked items (all closed)
```

## Running it

### Tests (the interesting part)

```
# default suite — stdlib, no external deps needed
go test -race -count=1 ./...

# full integration suite against a real Postgres container (needs Docker)
go test -race -count=1 -tags integration ./internal/storage/postgres/...
```

The integration run includes the concurrency torture test called out in
`DESIGN.md` §10: 200 goroutines × 25 ops = 5,000 transfers with `FOR UPDATE`
locking, asserting global sum == 0 and no negative balances. This is the
empirical proof that the locking strategy is correct.

### The server

```
# in-memory mode — no database required
go run ./cmd/api/

# postgres mode — bring up Postgres however you like, then:
DATABASE_URL="postgres://user:pass@localhost:5432/ledger" go run ./cmd/api/
```

Env vars (all optional, all have defaults): `PORT`, `DATABASE_URL`,
`LOG_LEVEL`, `LOG_FORMAT`, `READ_TIMEOUT`, `WRITE_TIMEOUT`, `IDLE_TIMEOUT`,
`SHUTDOWN_TIMEOUT`.

Dev auth tokens (hardcoded in `main.go`, replace with real JWT/JWKS in
production):

- `dev-admin-token` — admin role
- `dev-user-1-token`, `dev-user-2-token` — regular users

### API

Nine endpoints per `DESIGN.md` §7: `POST /accounts`, `GET /accounts/{id}`,  
`GET /accounts/{id}/transactions`, `POST /transfers`, `POST /deposits`,  
`POST /withdrawals`, `GET /reconcile` (admin), `GET /healthz`,  
`GET /readyz`, plus `GET /metrics` for scrape. Mutating endpoints require an  
`Idempotency-Key` header. Money is always `{"amount_minor": 1999, "currency": "USD"}` — never a float.