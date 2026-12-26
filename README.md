# codebuddy-adapter
Codebuddy-adapter是一个用 Go 编写的 API 转接层：对外提供 **Anthropic Messages API**，对内调用 CodeBuddy 的 OpenAI 兼容 Chat Completions 接口，让 Claude Code 等 Anthropic 客户端可以使用 CodeBuddy 的模型。
