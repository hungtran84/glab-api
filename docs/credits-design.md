# User Profiles, Credits Ledger, and Future Purchase Design

## Implemented (Phase 1)

- **users**: persistent user profile keyed by UUID with unique email, OAuth provider, display name, avatar URL, role (`user` | `admin`), status, timestamps, and cached `balance`.
- **credit_ledger**: append-only ledger of all balance changes (`signup_bonus`, `lab_start`, `lab_refund`, `purchase`, `admin_adjust`), guarded by a `UNIQUE (idempotency_key)` constraint so retries and concurrent requests never double-credit or double-refund.
- **lab_runs**: persistent history of every lab execution, linked to the Kubernetes `LabSession` name, tracking cost, status, `started_at`, `ready_at`, `ended_at`, `end_reason` (`done`, `expired`, `idle`, `interrupted`, `user_stop`, `failed`), and `check_passed`.
- **Refund rules**:
  - Full refund if lab creation fails or if the environment ends with `Interrupted` (for example Spot preemption) or `Failed` (system fault).
  - No refund when the user stops the lab or when the lab expires by TTL or idle timeout.
- **Feature toggle**: when `DB_DRIVER=none`, the account module is disabled and `glab-api` behaves identically to prior releases.

## Future Credit Purchases (Design Only, Not Yet Implemented)

Migration v3 pre-creates two tables for future top-ups:

- **packages**: purchasable credit bundles (for example `100 coins = $5.00 USD`, `price_cents = 500`).
- **orders**: checkout attempts linking `user_id`, `package_id`, payment `provider`, `provider_order_id`, and `status` (`pending`, `paid`, `failed`, `refunded`).

### Planned Checkout & Webhook Flow

1. Authenticated user selects a package; API creates a `pending` order and redirects to the payment provider's hosted checkout page.
2. Payment provider sends a signed webhook on payment completion.
3. API verifies the webhook signature, opens a database transaction, marks the order `paid`, and inserts `+coins` into `credit_ledger` with `reason = 'purchase'` and `idempotency_key = 'webhook:<provider>:<event_id>'`.
4. Duplicate webhook deliveries hit `ON CONFLICT (idempotency_key) DO NOTHING` and return HTTP 200 without double-crediting.

### Payment Provider Notes for Vietnam

- **Stripe** currently has limited support for Vietnam-registered business entities; verify eligibility before choosing it.
- **Merchant of Record (global cards + tax handling)**: **Lemon Squeezy** or **Paddle** are strong alternatives for international sales from Vietnam.
- **Domestic Vietnam payments**: **VNPay** or **MoMo** can be added as additional providers behind the same `orders` table and webhook-to-ledger pattern.
