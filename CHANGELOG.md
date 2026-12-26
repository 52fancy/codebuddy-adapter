# Changelog

## 2026-12-26

### Changed

- 全面重构代码：按职责拆分为 `catalog.go`、`stream.go` 等文件，统一上游 SSE 解析与工具调用收集逻辑，流式和非流式响应共用同一套转换代码。
- 客户端口令校验覆盖 `/v1/messages`、`/v1/messages/count_tokens`、`/v1/models`，并统一校验 HTTP 方法。
- 不保留“上游返回 401 时强制刷新并重试一次请求”的逻辑：token 仅在过期时按需刷新，以及后台按 5–30 分钟随机间隔主动刷新。

## 2026-12-25

### Added

- 后台随机主动刷新 token：
  - 启动后（未使用静态 `-token`、使用凭据文件时）会启动后台协程；
  - 每隔随机 5–30 分钟主动用 refresh token 调用刷新接口续期一次；
  - 刷新成功会更新内存与 `credentials.json`，并打印一次 `CodeBuddy token refreshed proactively`；
  - 刷新失败只打印一次错误，然后按下一个随机间隔继续，不会影响正常请求路径；
  - 每次刷新前仍会检查凭据文件是否被外部更新（比如重新 `-login`），有更新会先加载新凭据再刷新。
  - 这样可以在 token 真正过期前持续续期，尽量降低出现 401 的概率。
