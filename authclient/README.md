# NoGraph_AuthClient

共享认证中间件包 `authclient`，用于业务服务统一完成：

- 解析 `Authorization` 请求头中的 ******
- 调用 auth `verify` 接口
- 区分令牌无效与 auth 服务异常
- 将认证用户写入 request context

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

或直接使用：

```go
router.Use(authclient.MustVerifyMiddleware(authclient.Config{VerifyURL: "http://auth-service.internal/verify"}))
```

在下游 handler 中读取用户身份：

```go
user, ok := authclient.UserFromContext(r.Context())
```
