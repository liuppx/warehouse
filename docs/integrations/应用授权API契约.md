# 社区应用授权 API 契约

Warehouse 为已登记的社区应用提供统一的资产授权。Knowledge 是首个接入方。新增应用只需在 Node 应用中心登记自己的应用和精确回调并上架，在应用后端实现请求、交换和撤销，在浏览器实现回调页，无需给 Warehouse 添加产品路由。本文与 [OpenAPI](../openapi/warehouse.openapi.yaml) 描述同一套接口。用户操作见[用户指南](../clients/用户指南.md#25-授权社区应用访问目录)。

## 1. 用户授权的粒度

Node 应用中心是应用信息的唯一来源。Warehouse 没有首次接入、应用开户或全局批准流程。每次授权只属于作出决定的 Warehouse 用户和指定应用，同一用户可以为不同业务资源分别授权。即使两个用户向同一个应用授权同名目录，凭证、目录内容、到期时间和撤销仍然相互独立。

应用发起申请时，Warehouse 的 `pending` 记录只用于短期关联，`owner_user_id` 为空，不能访问资产。用户在 Warehouse 登录并批准或拒绝时，服务端按当前登录身份原子写入 `owner_user_id`。应用不能代填用户 ID。只有批准并兑换成功才产生有效凭证。用户授权列表和撤销操作按当前用户隔离。

### 流程与状态

接入应用后端创建授权请求 → 用户打开 Warehouse 授权页面并登录 → 用户选择资产空间、目录、允许的操作和有效期 → Warehouse 记录批准或拒绝并回到接入应用 → 接入应用后端凭原始 PKCE verifier 交换一次性 code → Warehouse 签发范围受限、可撤销、有期限的 Tool credential。

接入应用的用户身份和 Warehouse 的用户身份由各自服务验证。Warehouse 必须验证当前用户对所选路径的实际权限。接入应用的登录 JWT 不作为 Warehouse 用户凭证，也不能代替用户批准。

请求状态为 pending、approved、denied 或 expired。批准并成功交换后，授权状态为 active。用户或应用撤销后为 revoked。过期和撤销必须在每次 Tool 调用时生效。

创建请求必须显式提供 `scopes`。Knowledge 目录导入仅申请 `asset:read`。允许范围为 asset:read 和 asset:write。首期不允许通过本流程授予删除权限。Warehouse 授权页可以缩小请求的 scope 和有效期，并要求用户选择实际的 path prefix。路径可以来自 `/personal`、`/apps` 或 `/services` 资产空间，必须指定具体目录且不能授权整个资产空间根路径。最终仍受当前用户权限和 UCAN app scope 限制。

## 2. 应用登记与授权边界

应用在 Node 应用中心登记一次。Warehouse 从配置好的 `identity.node_url` 调用 `POST /api/v1/public/identity/authorize/validate`，只提交 `appId`、`redirectUri`、`clientType: "web"`。它要求返回的 ID、回调、类型完全匹配、名称非空且 `data.isOnline === true`。应用名称来自 Node，Warehouse 不接受调用方自报的名称或权限上限。

| 信息 | 保存位置 | 何时变化 |
| --- | --- | --- |
| 应用标识 `applications.uid`、名称、已登记回调、上架状态 | Node 应用中心 | 发布或更新应用时 |
| 应用 ID、名称快照、回调、PKCE challenge、请求权限、期限和用户决定 | Warehouse 的 `warehouse_integration_authorizations` | 每次发起请求创建一行，审批、交换、撤销更新同一行 |
| 业务资源、发起人、随机 state、PKCE verifier 和获准访问的凭证 | 接入应用后端 | 每次请求独立保存，终态清理临时材料 |

采用公开客户端的授权码流程。`appId` 是公开标识，无法证明发起请求的进程属于该应用。Warehouse 只把一次性 code 发回登记地址，只有同时持有 code 和原始 verifier 的应用才能换取凭证。应用必须核对随机 state、当前用户和本地待授权记录，拒绝不匹配或已经处理过的回调。用户在 Warehouse 核对应用、返回域名和钱包后主动批准。此流程不签发登录会话，用户钱包登录仍由两个服务独立处理。

- `state` 至少有 128 位随机熵，使用 22 到 256 字符的 URL 安全字符串。verifier 使用 43 到 128 个 PKCE 允许的字符，由服务端生成并保存。仅支持 S256。
- 申请、查看申请摘要、批准、拒绝和兑换都会查询 Node。回调不匹配或应用已下架时返回 403。名称改变时重新申请。缺少上架状态或 Node 不可用时停止签发。授权列表、详情、用户撤销和凭证撤销可独立使用。
- 统一可申请 `asset:read` 和 `asset:write`，不提供删除权限。用户可以缩小范围，写入须主动勾选。应用上架只允许发起申请。每次资产操作仍受用户当前权限、批准的动作、路径和有效期限制。
- 下架停止新的签发，已有凭证仍按原有效期运行，停用前应撤销。应用侧只保存本站业务范围内的加密凭证。明文仅在兑换和该请求的幂等恢复响应中出现。

### 2.1 不同应用如何发起用户授权

例如 Knowledge 在 Node 登记 `https://knowledge.example/warehouse/authorize/callback`。Chat 可以使用自己的 `applications.uid` 和 `https://chat.example/storage/callback`。各应用独立实现以下步骤。

1. 将自己服务的 HTTPS 回调页添加到该应用的 `redirectUris`，完成上架。开发环境可使用 localhost 或 127.0.0.1 的 HTTP 回调。
2. 服务端生成 state 和 PKCE 参数，创建请求并把浏览器引导到返回的 `authorizationUrl`。只允许配置的 Warehouse origin 和 `/authorize` 路径。
3. 在回调页读取 URL fragment 并立即清除，禁止第三方脚本和请求日志收集回调内容。把 state 和 code 或拒绝结果提交给本应用服务端。
4. 后端校验发起人和业务资源，交换成功后保存授权 ID、目录、权限、到期时间和加密凭证。拒绝时清理临时记录，不调用交换接口。
5. 按第 5、6 节访问和撤销。接入更多应用无需修改 Warehouse 路由、YAML 或重启服务。

### 2.2 请求幂等性

创建、批准、拒绝和交换都要求 `Idempotency-Key`，长度为 8 到 200 个字符。为每次新的操作生成独立随机值，网络重试时保留原值和原请求体。授权创建按 client 隔离，批准和拒绝按授权记录及用户校验，交换还绑定一次性 code。请求时间和授权到期时间均使用带时区的 RFC 3339 格式。

## 3. 创建授权请求

POST /api/v2/public/integrations/authorizations

请求体使用 Node 应用 ID 和精确回调。无需 Basic 或用户 JWT。

请求头：

    Idempotency-Key: <客户端生成的唯一值>
    X-Request-ID: <请求关联标识>

请求体：

    {
      "appId": "<Node applications.uid>",
      "redirectUri": "https://app.example/warehouse/authorize/callback",
      "state": "<接入应用生成的随机 state>",
      "codeChallenge": "<base64url(SHA-256(code_verifier))>",
      "codeChallengeMethod": "S256",
      "scopes": ["asset:read"],
      "expiresIn": 2592000
    }

redirectUri 必须与 Node 中该应用的登记值精确匹配。scopes 为允许 scope 的非空子集。expiresIn 从创建请求时起计算凭证的最晚到期时间，只允许 86400、604800 或 2592000 秒，默认 2592000 秒。授权响应中的 `clientId` 对应请求的 `appId`。该请求不指定最终资产路径。授权请求本身有效 10 分钟，与凭证有效期分开。

成功响应 201 Created：

    {
      "id": "war_01J...",
      "requestId": "<至少 256 位随机、不含敏感信息的 opaque 值>",
      "authorizationUrl": "https://warehouse.example/authorize?requestid=...",
      "expiresAt": "2026-12-24T10:10:00Z",
      "maxExpiresAt": "2027-01-23T10:00:00Z"
    }

同一 client 和 Idempotency-Key 的重试返回同一请求，不重复创建。

`requestId` 与数据库授权 ID 分离，至少有 256 位随机熵。授权页面用它读取最小的待审批摘要。摘要只包含授权 ID、应用 ID 和名称、回调来源、申请 scopes、过期时间与当前状态，不泄露用户资料、PKCE challenge、接入应用 state 或凭证信息。请求 ID 不代表批准，批准仍要求 Warehouse 用户 JWT。批准或拒绝后，该记录只对作出决定的用户可见。

## 4. 用户查看与批准

授权页面是浏览器页面路由，不是 API。Warehouse 页面应显示注册时配置的应用名称、wallet owner、用户选择的资产空间与目录、scope 和有效期。目录选择器读取用户可访问的 personal、apps 和 services 空间。拒绝与批准都需要用户明确操作。

### 4.1 查询待审批请求

GET /api/v2/public/integrations/requests/{requestid}

鉴权：Warehouse 用户 JWT。待审批请求尚无 owner，任何已登录用户都可以读取最小申请摘要。批准时当前登录用户成为 owner，并须通过 Warehouse 自身的资产路径权限检查。响应同时返回 10 分钟请求有效期 `expiresAt` 与凭证有效期上限 `maxExpiresAt`。

成功响应：

    {
      "id": "war_01J...",
      "clientId": "example.app",
      "clientName": "Example application",
      "callbackOrigin": "https://app.example",
      "scopes": ["asset:read"],
      "expiresAt": "2026-12-23T10:10:00Z",
      "maxExpiresAt": "2027-01-22T10:00:00Z",
      "status": "pending"
    }

### 4.2 查询当前用户授权

GET /api/v2/public/integrations/authorizations

鉴权：Warehouse 用户 JWT。只返回当前登录用户自己的请求和授权。可选查询参数 clientId、status、pageSize 和 pageToken。

GET /api/v2/public/integrations/authorizations/{authorizationid}

鉴权：Warehouse 用户 JWT。只能读取当前用户自己的记录。

成功响应对象：

    {
      "id": "war_01J...",
      "clientId": "example.app",
      "clientName": "Example application",
      "status": "active",
      "scopes": ["asset:read"],
      "pathPrefixes": ["/apps/example-app/documents"],
      "expiresAt": "2027-01-23T10:00:00Z",
      "createdAt": "2026-12-24T10:00:00Z"
    }

响应不包含 Tool credential secret。

### 4.3 批准

POST /api/v2/public/integrations/authorizations/{authorizationid}:approve

鉴权：Warehouse 用户 JWT。用户选择的路径必须存在于当前用户自己的资产空间，并属于其当前可访问范围。每次选择 1 到 20 个互不包含的目录，支持跨空间选择。当前从对象前缀识别目录，至少需要一个下级文件。不可提交空间根、相对路径、重复目录、点段、反斜线或连续斜线。用户须有读取权限，写入还要求创建权限，实际覆盖文件时还会检查更新权限。若当前身份带有 UCAN 应用范围限制，读写必须分别满足对应能力，不能扩大到其他应用、个人或服务空间。批准 scope 只能等于或小于请求 scope，批准有效期不得晚于请求中的凭证有效期上限 `maxExpiresAt`。

请求体：

    {
      "scopes": ["asset:read"],
      "pathPrefixes": ["/apps/example-app/documents"],
      "expiresAt": "2027-01-23T10:00:00Z"
    }

成功响应 200 OK：

    {
      "id": "war_01J...",
      "status": "approved",
      "redirectUrl": "https://app.example/warehouse/authorize/callback#code=...&state=..."
    }

redirectUrl 只能指向登记的 redirectUri。code 和 state 放在 URL fragment 中，避免进入 HTTP 请求日志和 Referer。Warehouse 不得把 code 写入第三方域名、日志或其他返回字段。接入应用回调页读取 fragment 后应立即清除地址栏参数。

### 4.4 拒绝

POST /api/v2/public/integrations/authorizations/{authorizationid}:deny

鉴权：Warehouse 用户 JWT。成功响应 200 OK，返回状态 denied 和指向已登记的接入应用 redirect URI 的 redirectUrl。拒绝不签发 code 或 credential。

## 5. 交换授权码

POST /api/v2/public/integrations/codes:exchange

提交创建时的 `appId`、回调地址、一次性 code 和 PKCE verifier。

请求头：

    Idempotency-Key: <与本次 code 交换绑定的唯一值>
    X-Request-ID: <请求关联标识>

请求体：

    {
      "code": "<一次性 code>",
      "appId": "<Node applications.uid>",
      "redirectUri": "https://app.example/warehouse/authorize/callback",
      "codeVerifier": "<接入应用后端保存的 verifier>"
    }

code 有效期为 60 秒。Warehouse 原子地验证并消费 code，校验 client、redirect URI、有效期和 PKCE verifier，再按用户批准的 scope 和路径签发 Tool credential。

成功响应 200 OK：

    {
      "authorizationId": "war_01J...",
      "credentialId": "wt_01J...",
      "secret": "wts_...",
      "scopes": ["asset:read"],
      "pathPrefixes": ["/apps/example-app/documents"],
      "expiresAt": "2027-01-23T10:00:00Z"
    }

相同 client 和 Idempotency-Key 在 10 分钟内重试，必须返回同一交换结果且不能创建第二个 credential。Warehouse 应加密保留该窗口内的响应。使用不同 key 重用已消费 code 返回 409 CONFLICT。窗口结束后，无法恢复响应的调用方必须重新发起授权。

### 5.1 使用凭证

应用后端以 `Authorization: Bearer <secret>` 调用 `POST /api/v1/public/tools/warehouse/call`。目录查询使用带末尾斜线的前缀，确保 `docs/` 不包含 `docs2/`。具体操作和内容大小限制见[资产 Tool 契约](资产Tool契约.md)。

```json
{
  "name": "warehouse.object.list",
  "arguments": {"prefix": "/apps/example-app/documents/", "delimiter": "/"}
}
```

应用应将返回的 `authorizationId` 和加密凭证绑定到自己的用户与业务资源。每次请求同时受授权记录、用户当前权限、操作和路径边界约束。撤销或过期后应用应提示重新授权，不得自动改用权限更大的凭证。

## 6. 撤销授权

POST /api/v2/public/integrations/authorizations/{authorizationid}:revoke

鉴权：Warehouse 用户 JWT。Warehouse 只允许当前授权 owner 撤销。操作幂等，成功响应：

    {
      "id": "war_01J...",
      "status": "revoked"
    }

用户可在 Warehouse「密钥管理 → 应用授权」中逐条撤销。应用签发的凭证不会出现在手工 Tool 凭证列表，也不能通过手工轮换延长有效期。Tool credential 检查必须引用授权状态，确保撤销后后续 Tool 调用立即失败。撤销接口不得返回或重新签发 secret。

应用持有该次授权的 Tool credential 时也可主动撤销。

POST /api/v2/public/integrations/clients/authorizations/{authorizationid}:revoke

使用 `Authorization: Bearer <本次授权的 Tool secret>`。只允许撤销这条记录。即使撤销成功后的响应丢失，同一凭证仍可重试撤销。它无法继续访问资产，也不能撤销其他授权。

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
| 401 | UNAUTHORIZED | 用户、撤销凭证或兑换材料无效 |
| 403 | FORBIDDEN | 用户无路径权限或操作超出批准范围 |
| 404 | NOT_FOUND | 授权请求或授权记录不存在 |
| 409 | CONFLICT | code 重用、状态冲突或幂等键冲突 |
| 410 | GONE | 请求或 code 已过期 |
| 429 | TOO_MANY_REQUESTS | 限流 |
| 500 | INTERNAL_ERROR | 未预期服务错误 |
| 503 | SERVICE_UNAVAILABLE | 服务暂时不可用 |
| 504 | TIMEOUT | 上游服务超时 |

Warehouse 审计授权请求、批准、拒绝、交换、Tool 调用和撤销，记录 client、用户、scope、path prefix、结果及 request ID。不得记录 client secret、Tool secret、authorization code、PKCE verifier 或完整敏感请求体。新接口必须按社区规范实施认证、限流和审计。

## 8. 验收条件

| 场景 | 预期结果 |
| --- | --- |
| 两个应用分别申请，使用相同的创建幂等键 | 各自得到独立请求，显示各自的名称和回调。互换代码、回调或撤销目标均失败 |
| 选择 `/personal/demo/docs`、`/apps/demo/docs`、`/services/demo/docs` | 一次批准即可访问三个目录。`docs2` 不出现在清单中 |
| 用户缩小权限、拒绝或撤销 | 缩小后以实际批准范围为准。拒绝不发凭证。用户或对应应用撤销后无法继续读取 |
| 并发兑换、错误 verifier、过期代码 | 同一合法请求只产生一个凭证。错误 verifier、过期代码和不同键重复兑换均失败 |
| 两位用户分别向同一个应用授权相同的目录路径 | 各自只看到自己的文件和记录。撤销一人授权后另一人仍可访问 |
| 切换到另一用户，或停用新签发 | 其他用户看不到已确认的记录。原用户始终可以撤销 |

本地使用独立 PostgreSQL 测试库，库名须以 `_test` 结尾。测试会创建临时 schema、执行迁移并在结束后清理。省略连接参数时仅跳过该数据库集成测试。

```sh
WAREHOUSE_TEST_DATABASE_URL='postgresql://localhost/warehouse_test?sslmode=disable' \
  go test ./internal/interface/http/handler -run TestCommunityAuthorizationPostgres -count=1 -v
```

发布验收还需逐项核对下列行为。


- 未认证、无权用户不能查看、批准或撤销其他用户的授权。
- 接入应用不能指定或扩大用户最终批准的目录。
- scope 和有效期不能超过请求及用户批准范围。
- code 绑定 client、redirect URI 和 PKCE verifier，60 秒过期且只能消费一次。
- 同一 idempotency key 的 code 交换重试恢复同一结果，不签发多个 credential。
- 用户和接入应用任一方撤销后，受影响的 Tool 调用立即失败。
- 新接口错误包含规范字段，状态码和错误码一致。
- 自动化测试覆盖批准、拒绝、路径越权、scope 扩大、过期、重复交换、幂等重试、撤销、审计脱敏和并发交换。
- 真实端到端验证包括 Warehouse 用户登录、授权页目录选择、浏览器回调和接入应用后端 exchange。

## 9. 部署与升级

先升级 Node，确认校验响应包含明确的 `data.isOnline`。再升级 Warehouse 后端和 Web，最后发布使用 `appId` 的接入应用。配置示例见 [config.yaml.template](../../config.yaml.template)。

```yaml
identity:
  node_url: "https://identity.example"
integrations:
  exchange_master_key: "<首次部署时独立生成>"
```

授权页和分享链接使用请求的公开来源。反向代理终止 TLS 时，设置 `security.behind_proxy: true`，只向受信代理开放服务端口。用站点域名覆盖 `Host` 和 `X-Forwarded-Host`，用 `$scheme` 覆盖 `X-Forwarded-Proto`。直连时保留默认值 `false`，应用会忽略这两个转发头。升级前会检查配置，复制时仅从新版本配置移除 `integrations.public_url` 和 `server.public_url`，保留旧版本以便回退。

用 `openssl rand -base64 32` 生成 Warehouse 自己的交换加密密钥。它只保护批准和兑换的重试响应，所有实例使用相同值，升级时保留原值。留空将停用新签发。生产配置文件建议权限 `0600`。不要把密钥写入升级脚本或 Git。

应用授权的请求必填项和认证方式发生变化，统一使用 `/api/v2/public/integrations`，旧的 v1 授权路由不再保留。资产 Tool 和 Node 校验接口仍为 v1。确认反向代理同时转发 `/api/v1/` 和 `/api/v2/`。删除旧 `integrations.clients`，不再维护逐应用 secret 摘要、回调和权限白名单。尚未完成的旧请求需重新发起。旧授权可在「密钥管理 → 应用授权」撤销，名称快照缺失时显示原应用 ID。若旧应用依赖单独的只读上限，升级前须确认用户逐次批准的范围符合自身要求。应用应只请求业务所需的权限。
