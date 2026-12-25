# Knowledge 应用授权 API 契约

状态：跨服务实现已在本地完成，尚待 Knowledge 与 Warehouse PR 更新及 CI 验证，尚未部署

日期：2026-12-23

本文定义 Warehouse 如何让 Knowledge 从自己的产品流程发起目录授权，并由 Warehouse 用户确认。路径、方法、错误码遵循夜莺社区《后端接口规范》。Knowledge 消费侧流程与本契约配套维护在 knowledge 仓库的 docs/integrations/Warehouse应用授权API契约.md。

本文记录当前实现契约。API 定义已同步到 Warehouse OpenAPI。PR 合并和部署完成前，不能将此流程描述为已在生产环境上线。Warehouse 现有用户自助管理 Tool credential 的接口保持现有语义，并与 Knowledge 跨应用授权流程分开。

## 1. 流程与状态

Knowledge 后端创建授权请求 → 用户打开 Warehouse 授权页面并登录 → 用户选择目录、允许的操作和有效期 → Warehouse 记录批准或拒绝并回到 Knowledge → Knowledge 后端以 client 身份交换一次性 code → Warehouse 签发范围受限、可撤销、有期限的 Tool credential。

Knowledge 的用户身份和 Warehouse 的用户身份由各自服务验证。Warehouse 必须验证当前用户对所选路径的实际权限。Knowledge 的登录 JWT 不作为 Warehouse 用户凭证，也不能代替用户批准。

请求状态为 pending、approved、denied 或 expired。批准并成功交换后，授权状态为 active。用户或应用撤销后为 revoked。过期和撤销必须在每次 Tool 调用时生效。

授权申请默认只含 asset:read。允许范围为 asset:read 和 asset:write。首期不允许通过本流程授予删除权限。Warehouse 授权页可以缩小请求的 scope 和有效期，并要求用户选择实际的 path prefix。

## 2. OAuth client 与安全要求

- Warehouse 注册 Knowledge confidential client，登记唯一 HTTPS redirect URI、允许 scope 和 client secret。localhost 开发环境可以使用 HTTP 回调。
- Knowledge 后端通过 HTTP Basic 认证授权请求创建、code 交换和自身授权撤销。client secret 只存在于服务端配置。
- 创建请求和 code 交换必须使用 PKCE S256。Knowledge state 至少包含 128 位随机熵，verifier 符合 PKCE 长度要求。
- 授权请求有效期为 10 分钟。授权 code 由安全随机数生成，有效期为 60 秒，只能交换一次，并绑定 client、redirect URI、challenge 和批准范围。
- Tool credential secret 只在 code 交换响应中返回一次。任何后续查询都不返回 secret。
- Warehouse 必须在用户批准及每次 Tool 调用时再次检查用户权限、scope、path prefix、授权状态和有效期。
- 所有新接口要求 TLS，支持 X-Request-ID 并在错误响应中返回 request_id。

## 3. 创建授权请求

POST /api/v1/public/integrations/authorizations

鉴权：Knowledge OAuth confidential client，使用 HTTP Basic。

请求头：

    Authorization: Basic <client_id:client_secret>
    Idempotency-Key: <客户端生成的唯一值>
    X-Request-ID: <请求关联标识>

请求体：

    {
      "redirectUri": "https://knowledge.example/warehouse/authorize/callback",
      "state": "<Knowledge 生成的随机 state>",
      "codeChallenge": "<base64url(SHA-256(code_verifier))>",
      "codeChallengeMethod": "S256",
      "scopes": ["asset:read"],
      "expiresIn": 2592000
    }

redirectUri 必须与 client 注册记录精确匹配。scopes 为允许 scope 的非空子集。expiresIn 表示批准后凭证的最长有效期，只允许 86400、604800 或 2592000 秒，默认 2592000 秒。该请求不指定最终资产路径。授权请求本身有效 10 分钟，与凭证有效期分开。

成功响应 201 Created：

    {
      "id": "war_01J...",
      "requestId": "<至少 256 位随机、不含敏感信息的 opaque 值>",
      "authorizationUrl": "https://warehouse.example/authorize?requestid=...",
      "expiresAt": "2026-12-24T10:10:00Z",
      "maxExpiresAt": "2027-01-23T10:00:00Z"
    }

同一 client 和 Idempotency-Key 的重试返回同一请求，不重复创建。

`requestId` 与数据库授权 ID 分离，至少有 256 位随机熵。授权页面用它读取最小的待审批摘要。它只允许读取应用名称、申请 scopes、过期时间和 pending 状态，不泄露用户资料、PKCE challenge、Knowledge state 或凭证信息。请求 ID 不代表批准，批准仍要求 Warehouse 用户 JWT。审批成功后，当前登录用户成为授权 owner。

## 4. 用户查看与批准

授权页面是浏览器页面路由，不是 API。Warehouse 页面应显示应用名称、wallet owner、用户选择的目录、scope 和有效期。拒绝与批准都需要用户明确操作。

### 4.1 查询待审批请求

GET /api/v1/public/integrations/requests/{requestid}

鉴权：Warehouse 用户 JWT。待审批请求尚无 owner，任何已登录用户都可以读取最小申请摘要。批准时当前登录用户成为 owner，并须通过 Warehouse 自身的资产路径权限检查。响应同时返回 10 分钟请求有效期 `expiresAt` 与凭证有效期上限 `maxExpiresAt`。

成功响应：

    {
      "id": "war_01J...",
      "clientId": "knowledge",
      "clientName": "Knowledge",
      "scopes": ["asset:read"],
      "expiresAt": "2026-12-23T10:10:00Z",
      "maxExpiresAt": "2027-01-22T10:00:00Z",
      "status": "pending"
    }

### 4.2 查询当前用户授权

GET /api/v1/public/integrations/authorizations

鉴权：Warehouse 用户 JWT。只返回当前登录用户自己的请求和授权。可选查询参数 clientId、status、pageSize 和 pageToken。

GET /api/v1/public/integrations/authorizations/{authorizationid}

鉴权：Warehouse 用户 JWT。只能读取当前用户自己的记录。

成功响应对象：

    {
      "id": "war_01J...",
      "clientId": "knowledge",
      "clientName": "Knowledge",
      "status": "active",
      "scopes": ["asset:read"],
      "pathPrefixes": ["/personal/research/project-a"],
      "expiresAt": "2027-01-23T10:00:00Z",
      "createdAt": "2026-12-24T10:00:00Z"
    }

响应不包含 Tool credential secret。

### 4.3 批准

POST /api/v1/public/integrations/authorizations/{authorizationid}:approve

鉴权：Warehouse 用户 JWT。用户选择的路径必须存在且属于其当前可访问范围。批准 scope 只能等于或小于请求 scope，批准有效期不得晚于请求中的凭证有效期上限 `maxExpiresAt`。

请求体：

    {
      "scopes": ["asset:read"],
      "pathPrefixes": ["/personal/research/project-a"],
      "expiresAt": "2027-01-23T10:00:00Z"
    }

成功响应 200 OK：

    {
      "id": "war_01J...",
      "status": "approved",
      "redirectUrl": "https://knowledge.example/warehouse/authorize/callback#code=...&state=..."
    }

redirectUrl 只能指向登记的 redirectUri。code 和 state 放在 URL fragment 中，避免进入 HTTP 请求日志和 Referer。Warehouse 不得把 code 写入第三方域名、日志或其他返回字段。Knowledge 回调页读取 fragment 后应立即清除地址栏参数。

### 4.4 拒绝

POST /api/v1/public/integrations/authorizations/{authorizationid}:deny

鉴权：Warehouse 用户 JWT。成功响应 200 OK，返回状态 denied 和指向已登记 Knowledge redirect URI 的 redirectUrl。拒绝不签发 code 或 credential。

## 5. 交换授权码

POST /api/v1/public/integrations/codes:exchange

鉴权：创建请求时相同的 OAuth confidential client，使用 HTTP Basic。

请求头：

    Authorization: Basic <client_id:client_secret>
    Idempotency-Key: <与本次 code 交换绑定的唯一值>
    X-Request-ID: <请求关联标识>

请求体：

    {
      "code": "<一次性 code>",
      "redirectUri": "https://knowledge.example/warehouse/authorize/callback",
      "codeVerifier": "<Knowledge 后端保存的 verifier>"
    }

Warehouse 必须原子地验证并消费 code，校验 client、redirect URI、有效期和 PKCE verifier，再按用户批准的 scope 和路径签发 Tool credential。

成功响应 200 OK：

    {
      "authorizationId": "war_01J...",
      "credentialId": "wt_01J...",
      "secret": "wts_...",
      "scopes": ["asset:read"],
      "pathPrefixes": ["/personal/research/project-a"],
      "expiresAt": "2027-01-23T10:00:00Z"
    }

相同 client 和 Idempotency-Key 在 10 分钟内重试，必须返回同一交换结果且不能创建第二个 credential。Warehouse 应加密保留该窗口内的响应。使用不同 key 重用已消费 code 返回 409 CONFLICT。窗口结束后，无法恢复响应的调用方必须重新发起授权。

## 6. 撤销授权

POST /api/v1/public/integrations/authorizations/{authorizationid}:revoke

鉴权：Warehouse 用户 JWT。Warehouse 只允许当前授权 owner 撤销。操作幂等，成功响应：

    {
      "id": "war_01J...",
      "status": "revoked"
    }

用户也可在 Warehouse 的授权管理界面撤销 Knowledge。Tool credential 检查必须引用授权状态，确保撤销后后续 Tool 调用立即失败。撤销接口不得返回或重新签发 secret。

Knowledge OAuth confidential client 通过独立路径撤销自己创建的授权：

POST /api/v1/public/integrations/clients/authorizations/{authorizationid}:revoke

鉴权：HTTP Basic。Warehouse 只允许匹配授权 client 撤销。两个主体使用分开的路径，避免鉴权方式分派歧义。

## 7. 错误、限流和审计

所有新接口使用以下错误结构：

    {
      "code": "FORBIDDEN",
      "message": "The selected path is outside the user's accessible assets",
      "request_id": "req_..."
    }

| HTTP | code | 用途 |
| --- | --- | --- |
| 400 | INVALID_ARGUMENT | 参数、scope 或路径格式错误 |
| 401 | UNAUTHORIZED | 用户或 OAuth client 身份无效 |
| 403 | FORBIDDEN | 用户无路径权限或操作超出批准范围 |
| 404 | NOT_FOUND | 授权请求或授权记录不存在 |
| 409 | CONFLICT | code 重用、状态冲突或幂等键冲突 |
| 410 | GONE | 请求或 code 已过期 |
| 429 | TOO_MANY_REQUESTS | 限流 |
| 500 | INTERNAL_ERROR | 未预期服务错误 |
| 503 | SERVICE_UNAVAILABLE | 服务暂时不可用 |
| 504 | TIMEOUT | 上游服务超时 |

Warehouse 审计授权请求、批准、拒绝、交换、Tool 调用和撤销，记录 client、用户、scope、path prefix、结果及 request ID。不得记录 client secret、Tool secret、authorization code、PKCE verifier 或完整敏感请求体。新接口必须按社区规范实施认证、限流和审计。

Warehouse 的 `config.yaml` 登记每个 OAuth client 的 ID、client secret 的 SHA-256 校验值、固定 redirect URI allowlist 和允许 scopes。Warehouse 不保存可恢复的 client secret。交换响应的 10 分钟加密重放窗口使用 `integrations.exchange_master_key` 中的专用 AES-256-GCM master key。该密钥与 Tool secret 哈希分离。轮换前应等待全部未过期幂等重放记录超过 10 分钟。

## 8. 验收条件

- 未认证、无权用户不能查看、批准或撤销其他用户的授权。
- Knowledge 不能指定或扩大用户最终批准的目录。
- scope 和有效期不能超过请求及用户批准范围。
- code 绑定 client、redirect URI 和 PKCE verifier，60 秒过期且只能消费一次。
- 同一 idempotency key 的 code 交换重试恢复同一结果，不签发多个 credential。
- 用户和 Knowledge 任一方撤销后，受影响的 Tool 调用立即失败。
- 新接口错误包含规范字段，状态码和错误码一致。
- 自动化测试覆盖批准、拒绝、路径越权、scope 扩大、过期、重复交换、幂等重试、撤销、审计脱敏和并发交换。
- 真实端到端验证包括 Warehouse 用户登录、授权页目录选择、浏览器回调和 Knowledge 后端 exchange。

## 9. OpenAPI 与兼容策略

本文件记录当前实现契约。所有新接口已写入 docs/openapi/warehouse.openapi.yaml，OpenAPI 描述鉴权、请求、响应、错误和状态码，并通过仓库 lint。PR 合并和部署前不能描述为生产环境已经可用。

所有路由新增于 /api/v1/public，不改变现有 Warehouse API 语义。Warehouse 模板需配置 `integrations.public_url`、Knowledge client 注册信息，以及 `integrations.exchange_master_key` 中的独立 32 字节 base64 编码密钥。该密钥保存在 Warehouse 的 `config.yaml`，生产文件权限应为 `0600`，且在发布和重启间保持不变。可按以下方式生成密钥和 client secret 摘要：

```sh
openssl rand -base64 32
printf '%s' "$KNOWLEDGE_OAUTH_CLIENT_SECRET" | openssl dgst -sha256 -binary | base64
```

client secret 明文只配置在 Knowledge 服务端。摘要配置在 Warehouse 的 `integrations.clients[].secret_hash`。redirect URI 必须在两边逐字匹配。生产 redirect URI 与 Warehouse public URL 必须使用 HTTPS。后续删除或变更已发布字段时，应按社区 API 规范评估兼容性并提供迁移安排。
