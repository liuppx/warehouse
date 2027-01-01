# 公开分享链接 API 契约

本文定义从收到的 Warehouse 共享资源创建公开分享链接的 HTTP API。接口路径、认证、响应与错误契约遵循夜莺社区[后端接口规范](https://github.com/yeying-community/book/blob/main/yeying/specification/API.md)，OpenAPI 的机器可读定义见 [Warehouse OpenAPI](../openapi/warehouse.openapi.yaml)。

## 接口定义

| 项目 | 定义 |
| --- | --- |
| 分类 | `public` |
| 方法 | `POST` |
| 路径 | `/api/v2/public/share/links:derive` |
| 鉴权 | Warehouse 用户 Bearer Token 或登录会话。必须是已启用用户。 |
| 成功状态 | `201 Created` |
| 限流 | 每个认证用户每分钟最多 30 次，在集群所有节点间共享计数。此接口需要可用的 Redis 限流存储，单机未配置 Redis 或 Redis 不可用时返回 `503`。 |
| 审计 | 记录创建尝试、结果、操作者、资源标识和 request ID。 |

请求体使用 `application/json`。

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `resourceId` | string | 是 | 收到的 V3 共享资源标识。 |
| `relativePath` | string | 否 | 资源根目录下的文件路径。共享资源本身为文件时可省略。 |
| `mode` | string | 否 | `download` 或 `preview`，省略时使用 `download`。 |
| `expiresValue` | integer | 否 | 到期数值，`0` 表示不设置自定义期限。 |
| `expiresUnit` | string | 否 | `minute`、`hour`、`day`、`week`、`month`、`year` 或 `never`。使用 `never` 时应将 `expiresValue` 设为 `0`。 |

成功响应返回 `PublicShare` JSON。创建动作使用 HTTP `201`。

## 错误响应

错误响应统一包含 `code`、`message` 和 `request_id`。客户端按 `code` 判断错误，`message` 仅供阅读。

| HTTP 状态 | 错误码 | 说明 |
| --- | --- | --- |
| `400` | `INVALID_ARGUMENT` | 请求体无效或缺少资源标识。 |
| `401` | `UNAUTHORIZED` | 缺少有效认证。 |
| `403` | `FORBIDDEN` | 用户没有当前有效的读取授权。 |
| `404` | `NOT_FOUND` | 已授权资源中找不到目标文件。 |
| `405` | `METHOD_NOT_ALLOWED` | 请求方法不支持。 |
| `429` | `TOO_MANY_REQUESTS` | 该用户已达到创建频率上限，响应带 `Retry-After`。 |
| `500` | `INTERNAL_ERROR` | 创建过程发生内部错误。 |
| `503` | `SERVICE_UNAVAILABLE` | Redis 未配置或限流存储不可用，系统拒绝跳过限流继续创建；owner 节点不可用时也返回该状态。 |

## 权限与集群路由

请求必须通过 Warehouse 身份认证。创建操作校验调用者对 `resourceId` 的当前 `read` grant，并确认 grant 未撤销、未过期，资源仍可访问。创建公开链接之前再次校验授权，避免撤权与文件操作之间的竞态扩大访问权限。

Warehouse 根据已授权资源的 owner user ID 查询当前存储归属。文件检查与公开链接创建在 owner 负责节点执行。请求进入任一集群节点都适用同一流程，远程转发保留完整请求体和原有签名、归属代次校验。

公开链接仍绑定共享资源 owner 的文件。接收分享的用户不会因此获得 owner 的其他文件访问权限。

## 限流与审计

新接口在认证后按用户 ID 使用 Redis 共享固定窗口限流，每个用户每分钟最多 30 次。计数在多节点间共享。Redis 不可用时返回 `503 SERVICE_UNAVAILABLE`，不回退到节点内存计数。

Warehouse 为链接派生请求写结构化操作审计日志。审计字段包括动作名、调用者用户 ID、资源标识、处理结果、时间和 `request_id`。记录不包含认证凭证、请求头密钥或文件内容。拒绝请求也应能从 Warehouse 结构化日志中按事件和 request ID 查询。

## 路径迁移与发布

`POST /api/v1/public/share/create-from-resource` 已退役，不保留兼容路由，也没有专门的 tombstone handler。该路径按部署路由结构自然落入未匹配路由或公开分享访问路径的 method fallback，单机返回 `404`，集群返回 `405 METHOD_NOT_ALLOWED`，两者都不会再触发创建操作。前端和后端必须作为一个协调发布升级，不提供旧前端调用新后端的兼容窗口。

生产发布使用维护窗口或等效的流量闸门，期间暂停相关用户操作。先升级所有 Warehouse 后端节点并确认健康检查通过，再发布调用 v2 路径的前端静态资源，最后恢复用户流量。这样旧页面不会在后端已移除旧路径时继续调用，也不会让新前端请求尚未升级的后端。浏览器缓存中的旧脚本需要刷新后才会调用新路径。回滚必须将前端和全部后端恢复为同一旧版本组合。
