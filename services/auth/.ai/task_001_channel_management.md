# Task 001: Channel Management

## Overview
Implement channel creation, joining, and leaving functionality for authenticated users. Channels can be either public or private, with ownership transfer capabilities and join request workflows for private channels.

> **Blocked on auth.** Every route here is authenticated, but NoGraph has no auth layer yet — no JWT helper, no middleware, no OAuth routes. `internal/config` carries the GitHub/JWT env vars and `internal/models` defines `User`/`OAuthIdentity`, but nothing consumes them. Either land auth first, or build channels against a temporary middleware that injects a user ID into the request context and swap it later.

## Requirements

### Functional Requirements
- A logged-in user can **create a channel** via `POST /channels`
  - Creator becomes the owner by default
  - Must specify channel name and visibility (public/private)
  - Optionally provide a description

- A logged-in user can **join a public channel** immediately via `POST /channels/{channel_id}/join`
  - Join request is automatic; no owner approval needed

- A logged-in user can **request to join a private channel** via `POST /channels/{channel_id}/join`
  - Join request is created in a pending state
  - Requires owner review and approval
  - Owner can approve via `POST /channels/{channel_id}/join-requests/{request_id}/approve`
  - Owner can reject via `POST /channels/{channel_id}/join-requests/{request_id}/reject`

- A logged-in user can **leave a channel** via `POST /channels/{channel_id}/leave`
  - User is removed from the member list
  - If user is the owner, ownership must be surrendered first

- A channel owner can **change visibility** (public ↔ private) via `PATCH /channels/{channel_id}`
  - Public channels can be made private
  - Private channels can be made public
  - Existing pending join requests are preserved when toggling visibility

- A channel owner can **transfer ownership** to another member via `POST /channels/{channel_id}/transfer-ownership`
  - Recipient must currently be a member of the channel
  - Owner can then leave the channel

## Data Models

New file `internal/models/channel.go`. Conventions follow `internal/models/user.go`: UUID primary keys with `gen_random_uuid()`, `TIMESTAMPTZ` timestamps, composite indices declared by sharing an index name across fields.

### Channel

```go
type Channel struct {
    ID          uuid.UUID  `json:"id" gorm:"type:uuid;primaryKey;default:gen_random_uuid()"`
    Name        string     `json:"name" gorm:"size:255;not null;uniqueIndex:idx_channels_name"`
    Description *string    `json:"description" gorm:"type:text"`
    OwnerID     uuid.UUID  `json:"owner_id" gorm:"type:uuid;not null;index:idx_channels_owner_created,priority:1"`
    IsPublic    bool       `json:"is_public" gorm:"not null;default:true"`
    CreatedAt   time.Time  `json:"created_at" gorm:"not null;default:now();index:idx_channels_owner_created,priority:2"`
    UpdatedAt   *time.Time `json:"updated_at"`
}
```

**Indices:** unique on `name`; composite `(owner_id, created_at)` for owner lookups.

⚠️ `UpdatedAt` is a GORM magic field name — GORM auto-populates it on create *and* update, so it will never be `NULL` as the original spec assumed. Either accept that (simplest, and `updated_at == created_at` reads fine) or rename the field and manage it manually. Decide before writing the migration.

### ChannelMember

```go
type ChannelMember struct {
    ID        uuid.UUID `json:"id" gorm:"type:uuid;primaryKey;default:gen_random_uuid()"`
    ChannelID uuid.UUID `json:"channel_id" gorm:"type:uuid;not null;uniqueIndex:idx_channel_members_channel_user,priority:1"`
    UserID    uuid.UUID `json:"user_id" gorm:"type:uuid;not null;uniqueIndex:idx_channel_members_channel_user,priority:2;index:idx_channel_members_user_id"`
    JoinedAt  time.Time `json:"joined_at" gorm:"not null;default:now()"`
}
```

**Indices:** composite unique `(channel_id, user_id)`, plus a single-column index on `user_id`.

The original spec also listed a standalone index on `channel_id`. It is omitted here as redundant: `channel_id` is the leading column of the composite unique index, so Postgres already serves "members of a channel" lookups from it. `user_id` genuinely needs its own index because it is *not* leading.

The original spec carried a deprecated `is_owner` column kept for backward compatibility. **Drop it.** This is a greenfield Go port with no legacy rows to migrate, so there is no transition to support — ownership lives solely in `Channel.OwnerID`.

### ChannelJoinRequest

```go
type JoinRequestStatus string

const (
    JoinRequestPending  JoinRequestStatus = "pending"
    JoinRequestApproved JoinRequestStatus = "approved"
    JoinRequestRejected JoinRequestStatus = "rejected"
)

type ChannelJoinRequest struct {
    ID           uuid.UUID         `json:"id" gorm:"type:uuid;primaryKey;default:gen_random_uuid()"`
    ChannelID    uuid.UUID         `json:"channel_id" gorm:"type:uuid;not null;index:idx_channel_join_requests_channel_id"`
    UserID       uuid.UUID         `json:"user_id" gorm:"type:uuid;not null;index:idx_channel_join_requests_user_id"`
    Status       JoinRequestStatus `json:"status" gorm:"type:varchar(16);not null;default:'pending'"`
    RequestedAt  time.Time         `json:"requested_at" gorm:"not null;default:now()"`
    ReviewedAt   *time.Time        `json:"reviewed_at"`
    ReviewedByID *uuid.UUID        `json:"reviewed_by_id" gorm:"type:uuid"`
}
```

Go has no enum type; a string-backed named type plus constants is the idiom, with a `CHECK` constraint in SQL doing the real enforcement.

⚠️ **The "one pending request per user per channel" rule cannot be expressed in a GORM tag.** It needs a *partial* unique index, which requires raw SQL in the migration:

```sql
CREATE UNIQUE INDEX idx_channel_join_requests_pending
    ON channel_join_requests (channel_id, user_id)
    WHERE status = 'pending';
```

Document this in the struct's doc comment so it isn't lost — the tags alone will not tell the next reader it exists.

## Request/Response Structures

The wire contract below is unchanged from the original spec. Define request/response structs in `internal/api/channels.go` with `json` tags matching exactly; do not serialize GORM models directly, since responses carry computed fields (`member_count`, `is_owner`, `is_member`) that aren't columns.

### Create Channel
**Request:** `POST /channels`
```json
{
  "name": "general",
  "description": "General discussion",
  "is_public": true
}
```

**Response:** `201 Created`
```json
{
  "id": "uuid",
  "name": "general",
  "description": "General discussion",
  "owner_id": "user_uuid",
  "is_public": true,
  "created_at": "2026-05-05T12:00:00Z",
  "member_count": 1
}
```

Creating a channel must insert the `Channel` row *and* a `ChannelMember` row for the creator in a single transaction. GORM is configured with `SkipDefaultTransaction: true`, so wrap it explicitly in `db.Transaction(...)`.

### Join Channel
**Request:** `POST /channels/{channel_id}/join`
```json
{}
```

**Response:** `200 OK` (public channel) or `202 Accepted` (private channel, request pending)
```json
{
  "message": "Joined channel" | "Join request submitted for review",
  "channel_id": "uuid",
  "status": "joined" | "pending_approval"
}
```

**Error:** `400 Bad Request` if user is already a member or has a pending request
```json
{
  "error": "User is already a member of this channel"
}
```

Check-then-insert races here. Rely on the unique indices to reject duplicates and translate the Postgres unique-violation error (SQLSTATE `23505`) into this 400, rather than trusting a prior `SELECT`.

### List My Channels
**Request:** `GET /channels?type=mine`
```
(Authenticated user only)
```

**Response:** `200 OK`
```json
{
  "channels": [
    {
      "id": "uuid",
      "name": "general",
      "description": "...",
      "owner_id": "user_uuid",
      "is_public": true,
      "is_owner": true,
      "member_count": 5,
      "created_at": "2026-05-05T12:00:00Z"
    }
  ]
}
```

Fetch `member_count` with a grouped join, not a per-row count query.

### Get Channel Details
**Request:** `GET /channels/{channel_id}`
```
(Authenticated user only)
```

**Response:** `200 OK`
```json
{
  "id": "uuid",
  "name": "general",
  "description": "...",
  "owner_id": "user_uuid",
  "is_public": true,
  "member_count": 5,
  "created_at": "2026-05-05T12:00:00Z",
  "is_owner": false,
  "is_member": true,
  "members": [
    {
      "user_id": "uuid",
      "provider": "github",
      "provider_user_id": "123",
      "joined_at": "2026-05-05T12:01:00Z"
    }
  ]
}
```

**Error:** `403 Forbidden` if channel is private and user is not a member

Member entries expose `provider` / `provider_user_id` from `OAuthIdentity`, so this needs a join through `oauth_identities`. A user may have several identities; decide which one is shown (earliest by `created_at` is the obvious default) and note it.

### Leave Channel
**Request:** `POST /channels/{channel_id}/leave`
```json
{}
```

**Response:** `200 OK`
```json
{
  "message": "Left channel successfully"
}
```

**Error:** `400 Bad Request` if user is the owner
```json
{
  "error": "Owner must transfer ownership before leaving"
}
```

### Transfer Ownership
**Request:** `POST /channels/{channel_id}/transfer-ownership`
```json
{
  "new_owner_id": "user_uuid"
}
```

**Response:** `200 OK`
```json
{
  "message": "Ownership transferred",
  "new_owner_id": "user_uuid"
}
```

**Error:** `400 Bad Request` if recipient is not a member
```json
{
  "error": "New owner must be a member of this channel"
}
```

### Approve/Reject Join Request (Owner Only)
**Request:** `POST /channels/{channel_id}/join-requests/{request_id}/approve`
```json
{}
```

**Response:** `200 OK`
```json
{
  "message": "Join request approved",
  "user_id": "user_uuid",
  "channel_id": "channel_uuid"
}
```

Approval flips `status` to `approved`, sets `reviewed_at` / `reviewed_by_id`, and inserts the `ChannelMember` row — one transaction.

**Reject Request:** `POST /channels/{channel_id}/join-requests/{request_id}/reject`
```json
{
  "reason": "optional rejection reason"
}
```

**Response:** `200 OK`
```json
{
  "message": "Join request rejected",
  "user_id": "user_uuid",
  "channel_id": "channel_uuid"
}
```

⚠️ The request body accepts `reason`, but `ChannelJoinRequest` has nowhere to store it. Either add a `RejectionReason *string` column or drop the field from the contract. Unresolved in the original spec.

### List Pending Join Requests (Owner Only)
**Request:** `GET /channels/{channel_id}/join-requests?status=pending`
```
(Authenticated owner only)
```

**Response:** `200 OK`
```json
{
  "requests": [
    {
      "id": "request_uuid",
      "user_id": "user_uuid",
      "provider": "github",
      "provider_user_id": "123",
      "requested_at": "2026-05-05T12:00:00Z",
      "status": "pending"
    }
  ]
}
```

### Update Channel (Owner Only)
**Request:** `PATCH /channels/{channel_id}`
```json
{
  "name": "general-chat",
  "description": "General discussion and chat",
  "is_public": false
}
```

**Response:** `200 OK`
```json
{
  "id": "uuid",
  "name": "general-chat",
  "description": "General discussion and chat",
  "is_public": false,
  "updated_at": "2026-05-05T12:05:00Z"
}
```

This is a PATCH, so absent fields must be left untouched — distinguishing "field omitted" from "field set to zero value" requires pointer fields (`*string`, `*bool`) in the request struct. Passing a partially-populated model to `db.Save` would blank the missing columns.

## Authorization Rules
- **Create channel**: any authenticated user
- **View public channel details**: any authenticated user
- **View private channel details**: owner + members only
- **Join public channel**: any authenticated user not already a member
- **Request to join private channel**: any authenticated user not already a member and no pending request
- **Approve/reject join requests**: channel owner only
- **Leave channel**: any member except the owner (must transfer ownership first)
- **Transfer ownership**: channel owner only
- **Update channel**: channel owner only
- **List pending join requests**: channel owner only

## Routing

Follow the sub-router convention in `internal/api/health.go`. Add `internal/api/channels.go`:

```go
func (s *Server) channelRoutes(r chi.Router) {
    r.Route("/channels", func(r chi.Router) {
        r.Post("/", s.handleCreateChannel)
        r.Get("/", s.handleListChannels)

        r.Route("/{channelID}", func(r chi.Router) {
            r.Get("/", s.handleGetChannel)
            r.Patch("/", s.handleUpdateChannel)
            r.Post("/join", s.handleJoinChannel)
            r.Post("/leave", s.handleLeaveChannel)
            r.Post("/transfer-ownership", s.handleTransferOwnership)

            r.Route("/join-requests", func(r chi.Router) {
                r.Get("/", s.handleListJoinRequests)
                r.Post("/{requestID}/approve", s.handleApproveJoinRequest)
                r.Post("/{requestID}/reject", s.handleRejectJoinRequest)
            })
        })
    })
}
```

Register it with one line in `NewRouter`: `s.channelRoutes(r)`. Read path params via `chi.URLParam(r, "channelID")` and parse with `uuid.Parse`, returning `400` on malformed UUIDs. All responses go through `writeJSON`.

## Migrations
- Add `migrations/000002_add_channel_tables.up.sql` and `.down.sql`, following the `000001_init_schema` pair.
- Create `channels`, `channel_members`, and `channel_join_requests`, with foreign keys to `users (id)`. Use `ON DELETE CASCADE` for membership and join-request rows; decide deliberately what a deleted owner should do to their channels.
- Include the partial unique index for pending join requests (see above) and a `CHECK` constraint on `status`.
- Name every constraint to match the GORM index name in the corresponding struct tag.
- The `.down.sql` drops the three tables in reverse dependency order.
- Migrations are applied by hand for now — there is no runner wired in yet.

## Testing
- Add schema assertions in `internal/models/channel_test.go` mirroring `user_test.go`: parse each struct with `gorm/schema.Parse` and assert the composite indices resolve as intended. These run without a database.
- Handler tests follow `internal/api/router_test.go` (`httptest` + `NewRouter`). Anything touching persistence needs a real Postgres; there is no test-database harness in the repo yet, so that is a prerequisite to write first.

## Notes
- Channel names are globally unique for simplicity (no namespacing by owner).
- Ownership lives only in `Channel.OwnerID`; there is no denormalized member-level owner flag in the Go port.
- The pending-request uniqueness guarantee comes from the partial unique index, which also prevents concurrent double-approval.
- All timestamps are `TIMESTAMPTZ` and should be written as UTC (`time.Now().UTC()`). The original spec's `TZ`-offset behavior was a quirk of the Python `utcnow()` helper and is intentionally not carried over.
