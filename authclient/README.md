# NoGraph_AuthClient

Shared `authclient` authentication middleware package for business services. It standardizes:

- ****** extraction from the `Authorization` header
- Remote auth `verify` endpoint calls
- Classification of invalid/revoked tokens vs auth service failures
- Injection of verified user identity into request context

## Quick Start

```go
mw, err := authclient.VerifyMiddleware(authclient.Config{
    VerifyURL:    "http://auth-service.internal/verify",
    Timeout:      300 * time.Millisecond,
    RetryCount:   1,
    RetryBackoff: 50 * time.Millisecond,
})
if err != nil {
    panic(err)
}

router.Use(mw)
```

Or use:

```go
router.Use(authclient.MustVerifyMiddleware(authclient.Config{VerifyURL: "http://auth-service.internal/verify"}))
```

Read user identity in downstream handlers:

```go
user, ok := authclient.UserFromContext(r.Context())
```
