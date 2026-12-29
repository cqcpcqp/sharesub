# HTTP API

## 管理员支付配置

- `GET /api/admin/payment-settings`：仅管理员读取配置，返回 `base_url`、`pid`、`enabled`、`revision`、`started_at`（未启用时为 null）、`key_configured`、`source`（database/environment）、`public_url`、`callback_ready`；不返回密钥或密文。
- `PUT /api/admin/payment-settings`：仅管理员更新，输入固定字段 `base_url`、`pid`、`key`、`enabled`、`revision`，返回与 GET 相同结构。`key` 为空保留原密钥；`revision` 必须匹配当前版本，否则返回冲突。首次 `enabled=true` 原子启用个人会员制；存量房主赠送 SVIP，其他有效成员赠送 VIP，均为 30 天，超额房主设置个人名额，重复启用不重赠。`enabled=false` 仅停用新收款，不撤销收费。具体操作见 `docs/membership.md`。

## 个人会员与房主名额

- `GET /api/membership`：当前用户会员。固定字段为 `user_id`、`tier`（none/vip/svip）、`expires_at`（可为 null）、`active`、`owner_limit_override`（null 表示默认名额）、`owner_limit`、`owned_plans`、`revision`、`source`、`billing_started`、`payment_enabled`。名额仅对有效 SVIP 的新增房主操作生效，已有 Plan 不因到期或额度降低而删除。
- `GET /api/membership/orders`：当前用户订单数组。
- `POST /api/membership/orders`：输入 `product`（vip/svip/upgrade）、`payment_method`（alipay/wxpay），返回 `{order, pay_url}`。金额由后端确定为 990/1990/1000 分。相同商品复用待支付订单及原支付方式；不同商品须先取消待支付订单。
- `POST /api/membership/orders/{orderID}/verify`：核实本人订单并返回订单；仅可信支付结果可发放权益。
- `POST /api/membership/orders/{orderID}/cancel`：返回 `{cancelled: true}`，只关闭本地待支付状态，不执行退款；晚到的真实支付仍核实处理。
- `GET /api/admin/users/{userID}/membership`、`GET /api/admin/users/{userID}/membership/orders`：仅管理员读取指定用户会员及订单。
- `PATCH /api/admin/users/{userID}/membership`：仅管理员调整，输入 `tier`、`expires_at`、`owner_limit_override`、`revision`、`reason`、`review_order_id`。名额覆盖范围 0–10000，null 恢复默认 2；调整需填写原因并匹配版本。`review_order_id` 为空表示普通调整，非空则在同一事务处理该用户的待核实到账订单。返回 `{updated: true}`。

订单固定字段：`id`、`user_id`、`product`、`amount_cents`、`upgrade_expires_at`、`payment_method`、`status`、`trade_no`、`created_at`、`expires_at`、`paid_at`、`service_expires_at`。时间及交易号未产生时为 null；状态为 pending/expired/paid/review_required。`review_required` 表示已核实到账但权益冲突，需管理员处理，不能提示用户再次支付；响应不包含商户密钥或密文。

VIP 升级补 10 元且不改变原到期时间；同等级续费追加 720 小时，过期重购从确认到账时开始。会员门禁按 API Key 所属用户校验，Plus/Pro 一致；房主到期不影响车内其他有效会员。支付回调使用 `GET/POST /api/payment/easypay/notify`；`GET /api/payment/return` 只验签跳转，不发放权益。完整业务规则见 `docs/membership.md`。

## 通用约定

- 管理接口使用 `Authorization: Bearer ss_session_...`。
- 网关接口使用 `Authorization: Bearer sk-sharesub-...`。
- JSON 请求必须包含一个完整对象，未知字段会返回 `400 invalid_json`。
- 份额使用整数基点：`10000` 表示 100%，`2500` 表示 25%。
- 成功响应直接返回对应 JSON 对象或数组，不额外包裹 `data` 字段。
- 错误响应结构固定为：

```json
{
  "error": {
    "code": "invalid_input",
    "message": "invalid input"
  }
}
```

## 健康检查

| 方法 | 路径 | 鉴权 | 用途 |
|---|---|---|---|
| `GET` | `/health` | 无 | 返回 `{"status":"ok"}` |
| `GET` | `/api/version` | 无 | 返回固定结构的应用版本和完整 Git revision |

## 身份与会话

| 方法 | 路径 | 鉴权 | 请求体 | 用途 |
|---|---|---|---|---|
| `POST` | `/api/auth/register` | 无 | `username`, `email`, `password`, `agreement` | 接受当前协议后注册并发送验证邮件 |
| `POST` | `/api/auth/email/verify` | 无 | `token` | 消费一次性邮箱验证 Token 并创建会话 |
| `POST` | `/api/auth/email/resend` | 无 | `email` | 为未验证账户重新发送验证邮件 |
| `POST` | `/api/auth/login` | 无 | `email`, `password` | 登录并创建会话 |
| `POST` | `/api/auth/logout` | 登录 Token | 无 | 注销当前会话 |
| `GET` | `/api/me` | 登录 Token | 无 | 获取当前用户 |
| `PATCH` | `/api/me` | 登录 Token | `username` | 修改唯一用户名 |
| `PATCH` | `/api/me/password` | 登录 Token | `current_password`, `new_password` | 修改密码、解除首次登录限制，并撤销当前 Token 之外的其他登录会话 |
| `PUT` | `/api/me/avatar` | 登录 Token | `multipart/form-data` 的 `avatar` 文件 | 上传或替换头像，支持 PNG、JPEG、WebP，最大 2 MiB |
| `DELETE` | `/api/me/avatar` | 登录 Token | 无 | 移除头像 |
| `GET` | `/api/users/{userID}/avatar` | 无 | 无 | 读取用户头像二进制 |

注册请求中的 `agreement` 结构固定为 `accepted`、`terms_version`、`privacy_policy_version` 和 `acceptable_use_version`。`accepted` 必须为 `true`，三个版本必须与服务端当前版本完全一致；用户、协议接受记录和首个邮箱验证 Token 在同一个事务中写入，接受时间由服务端生成。

注册成功返回 HTTP `202`，响应固定包含 `email`、`verification_expires_at` 和 `resend_available_at`，此时不会创建登录会话。邮件中的 `ss_verify_...` Token 默认 1 小时有效且只能使用一次；验证成功后返回 `user` 与完整的 `ss_session_...` Token。验证前使用正确密码登录会返回 `403 email_verification_required`。

重新发送接口对不存在的邮箱和已经验证的邮箱同样返回固定的 `accepted: true` 与 `resend_available_at`，避免暴露账户是否存在。对未验证账户，默认 1 分钟内不可重复发送，同一账户每小时最多创建 5 封验证邮件；超过限制分别返回 `429 email_resend_too_soon` 或 `429 email_verification_limited`。邮件服务不可用时返回 `502 email_delivery_unavailable`。验证 Token 无效、过期或已经使用时返回 `400 email_verification_invalid`。

登录或邮箱验证成功后返回的用户结构固定包含 `email_verified_at`、`avatar_url`、`role`、`is_admin` 和 `must_change_password`；`email_verified_at` 为 RFC 3339 时间字符串，未验证用户为 `null`。未配置头像时 `avatar_url` 为空字符串，配置后为带版本参数的站内图片地址。首次引导管理员在完成密码修改前只能访问当前用户、修改密码和退出登录接口。

## 个人仪表盘

| 方法 | 路径 | 鉴权 | 查询参数 | 用途 |
|---|---|---|---|---|
| `GET` | `/api/dashboard` | 登录 Token | `timezone` | 获取当前用户的 Token 与性能汇总、最近 24 小时趋势及最近 365 个本地自然日的每日用量 |

`timezone` 必须是有效的 IANA 时区名称，例如 `Asia/Shanghai`。响应包含 `today_tokens`、`total_tokens`、`today_web_search_calls`、`total_web_search_calls`、`performance`、固定 24 个小时桶的 `trend`，以及固定 365 个日期桶的 `daily_usage`。每个 `daily_usage` 项包含 `usage_date`（`YYYY-MM-DD`）、`request_count` 和 `token_usage`；日期边界按请求指定的时区计算，数组包含零用量日期并按日期升序排列。所有数据只聚合当前用户作为 Plan 成员实际发起的请求。

`today_tokens` 和 `total_tokens` 固定包含 `input_tokens`、`output_tokens`、`cached_tokens`、`cache_creation_tokens`、`image_input_tokens`、`image_output_tokens`、`image_count` 与 `total_tokens`，其中总 Token 为 Input 与 Output 之和，Cached、Cache Creation 和 Image Input 是 Input 的细分，Image Output 是 Output 的细分。`trend` 的每个小时桶固定包含 `bucket_start`、上述除 `total_tokens` 外的 Token 与图片字段，以及 `web_search_calls`。`performance` 包含今日请求数、成功率、最近一分钟 RPM/TPM、今日平均 TTFT、今日平均总耗时和今日实际使用的 Plan 数。

## OpenAI 账号

| 方法 | 路径 | 鉴权 | 请求体 | 用途 |
|---|---|---|---|---|
| `GET` | `/api/accounts` | 登录 Token | 无 | 列出当前用户拥有的 OpenAI 账号 |
| `POST` | `/api/accounts/openai/oauth/start` | 登录 Token | 无 | 创建带 PKCE 的 OAuth 授权流程 |
| `POST` | `/api/accounts/openai/oauth/complete` | 登录 Token | `state`, `code`, `config` | 交换授权码、保存账号与网关配置 |
| `PATCH` | `/api/accounts/{accountID}` | 登录 Token | 账号配置字段 | 账号所有者修改配置 |
| `POST` | `/api/accounts/{accountID}/oauth/start` | 登录 Token | 无 | 为指定账号开始重新授权 |
| `POST` | `/api/accounts/{accountID}/oauth/complete` | 登录 Token | `state`, `code` | 完成指定账号重新授权 |
| `POST` | `/api/accounts/{accountID}/token/refresh` | 登录 Token | 无 | 账号所有者使用现有 refresh token 立即刷新单个正常账号的 OAuth 凭据 |

OAuth 开始接口返回 `authorization_url` 和 `flow_id`。完成授权后，从回调 URL 中取得固定的 `state`、`code` 字段提交给完成接口。`config` 是包含以下字段的对象：

| 字段 | 约束 | 含义 |
|---|---|---|
| `name` | 1..100 个字符 | 账号显示名称 |
| `notes` | 最多 2000 个字符 | 账号备注 |
| `proxy_url` | 空字符串，或 `http://`、`https://`、`socks5://` URL | 该账号的独立出站代理 |
| `max_concurrency` | `0..100` | 最大并发请求数，`0` 表示不限制 |
| `rpm_limit` | `0..10000` | 每分钟请求上限，`0` 表示不限制 |
| `codex_fingerprint_mode` | `off`、`device`、`session`、`full` | 指纹收敛模式；新建账号默认 `off`，关闭收敛仍执行账号与 API Key 身份隔离 |
| `request_timezone` | 空字符串，或 `Asia/Singapore`、`Asia/Tokyo`、`Asia/Seoul`、`America/Los_Angeles`、`America/New_York`、`Europe/London` | 请求时区改写；默认空字符串表示关闭 |
| `fast_policy` | 规则数组，最多 50 条 | 当前账号的 OpenAI Fast/Flex 策略；账号层优先于成员 API Key 层 |
| `status` | `active`、`disabled`、`refresh_required` | 调度状态；OAuth 接入时固定保存为 `active` |

已有账号的指纹模式不会因默认值变化而改写；重新授权保留原配置。`off` 保留客户端标识之间的区别，`device` 统一设备，`session` 统一设备和会话并按 API Key 与客户端会话区分对话，`full` 统一设备、会话和对话。

`request_timezone` 非空时，Responses HTTP（含 compact）与 WebSocket 转发前改写请求：仅当用户消息文本整体是一个 `<environment_context>` 元素时，替换其中 `<timezone>` 为所选时区、`YYYY-MM-DD` 格式的 `<current_date>` 为该时区当天日期；`web_search` 类工具已有 `user_location` 时替换其 `timezone`；客户端带有 `Accept-Language` 时替换为 `en-US,en;q=0.9`。Images 请求不改写。修改该字段不会撤销 STATE 票据，重新授权保留原配置。

`fast_policy` 规则按顺序首条命中，指定成员规则优先于全局规则。每条规则包含 `service_tier`（`all`、`priority`、`flex`）、`action`（`pass`、`filter`、`force_priority`、`block`）、`user_ids`、`error_message`、`model_whitelist`、`fallback_action` 和 `fallback_error_message`。`priority` 在规则中表示 Fast 模式并同时匹配请求值 `fast` 与兼容别名 `priority`。`model_whitelist` 支持精确模型名与末尾 `*` 通配符；未命中白名单时执行 fallback 动作。

账号规则的 `filter`、`force_priority` 和 `block` 是最终决定；账号规则为空、未命中或结果为 `pass` 时继续执行当前 API Key 的规则。`force_priority` 即使请求未携带 `service_tier` 也会主动写入 ChatGPT Codex 上游当前接受的兼容值 `priority`；入站 `fast` 与 `priority` 均按 Fast 模式匹配，其他透传请求保留原始值。过滤或强制后的 service tier 同步用于请求成本统计。ShareSub 负责识别、过滤、改写或拦截该字段，实际 Fast/Flex 推理、额度消耗和模型可用性由 OpenAI 上游决定。

账号列表与已绑定 Plan 详情中的 `account` 返回 `id`、`owner_user_id`、上述配置、OpenAI 邮箱、ChatGPT Account ID、套餐类型、付费订阅有效期 `subscription_expires_at`、OAuth Token 到期时间、状态、最近错误和创建时间。`subscription_expires_at` 的固定类型为 RFC 3339 时间字符串或 `null`；当前没有取得订阅有效期时返回 `null`。未绑定账号的 Plan 固定返回 `account: null` 和 `plan.account_id: ""`。OAuth access token、refresh token 以及任何密文字段永远不会进入 JSON 响应。账号所有者和平台管理员可以修改配置、手动刷新令牌与重新授权；管理员操作不改变 `owner_user_id`，并以真实管理员身份记录审计事件。Plan 的所有有效成员都能通过 Plan 详情查看该账号的完整配置。

“OAuth Token 到期时间”是当前 OpenAI OAuth access token 的到期时间；`subscription_expires_at` 是 ChatGPT 当前付费订阅的有效截止时间，两者含义不同。API 服务默认每 5 分钟扫描一次，并提前 30 分钟使用 refresh token 自动换取新凭据，同时重新查询订阅有效期；请求与额度探测路径在剩余不足 2 分钟时也会触发同一刷新流程。刷新使用数据库租约锁和凭据条件更新，避免多实例重复刷新或覆盖刚完成的重新授权。连续刷新失败后账号会进入 `refresh_required` 状态。

## 共享方案、公开大厅与邀请

| 方法 | 路径 | 鉴权 | 请求体 | 用途 |
|---|---|---|---|---|
| `GET` | `/api/plans` | 登录 Token | 无 | 列出当前用户可见的方案 |
| `POST` | `/api/plans` | 登录 Token | `account_id`（可为空字符串）, `name`, `allocation_mode`, `owner_share_basis_points` | 创建方案；空账号可稍后绑定 |
| `GET` | `/api/plans/{planID}` | 登录 Token | 无 | 获取当前成员可见的方案详情 |
| `GET` | `/api/plans/{planID}/performance` | 登录 Token | `period`, `timezone` | 获取当前成员可见的性能、模型分布、Token 趋势及最近使用汇总；`period` 固定为 `today`、`30m`、`6h`、`12h` 或 `24h`；本日边界按 IANA 时区计算 |
| `GET` | `/api/plans/{planID}/errors` | 登录 Token | `period`, `timezone`, `page`, `page_size`, `username` | 分页获取与成功率同口径的非 2xx 请求明细；可选 `username` 按用户名不区分大小写的包含匹配筛选，空值表示全部，总数和分页使用相同筛选条件；`page_size` 为 `1..100` |
| `PATCH` | `/api/plans/{planID}` | 登录 Token | `name`、`description`，或 `allocation_mode` + `member_allocations`（三种操作只传一种） | 房主修改名称/描述，或将共享 Plan 转为固定分配 |
| `PATCH` | `/api/plans/{planID}/status` | 登录 Token | `status` | 房主归档或恢复 Plan |
| `DELETE` | `/api/plans/{planID}` | 登录 Token | 无 | 删除已经归档的 Plan |
| `PATCH` | `/api/plans/{planID}/owner` | 登录 Token | `member_id` | 将房主身份转让给有效成员 |
| `PATCH` | `/api/plans/{planID}/account` | 登录 Token | `account_id` | 首次绑定或改绑房主拥有的有效 OpenAI 账号 |
| `GET` | `/api/plans/{planID}/audit-events` | 登录 Token | 无 | 获取最近 100 条 Plan 活动记录 |
| `POST` | `/api/plans/{planID}/quota/refresh` | 登录 Token | 无 | 房主主动查询并更新账号额度窗口 |
| `GET` | `/api/plans/{planID}/quota/reset-credits` | 登录 Token | 无 | 有效成员查询 Codex 额度重置机会及到期时间 |
| `POST` | `/api/plans/{planID}/quota/reset` | 登录 Token | 无 | 房主消耗一次 Codex 额度重置机会并同步最新窗口 |
| `GET` | `/api/plans/{planID}/quota/reset-vote` | 登录 Token | 无 | 有效成员查询最近一次额度重置投票 |
| `POST` | `/api/plans/{planID}/quota/reset-votes` | 登录 Token | 无 | 非仅查看成员发起两小时额度重置投票并自动投赞成票 |
| `PATCH` | `/api/plans/{planID}/quota/reset-votes/{voteID}` | 登录 Token | `choice` | 有投票权的成员提交或修改 `support` / `oppose` 选择 |
| `GET` | `/api/public-plans` | 登录 Token | 无 | 获取大厅内全部公开 Plan；未绑定账号时 `plan.account_id` 和 `plan_type` 为空字符串，`subscription_expires_at` 为 `null` |
| `PATCH` | `/api/plans/{planID}/publication` | 登录 Token | `visibility`, `public_slots`, `public_share_basis_points` | 房主发布或取消公开 Plan |
| `POST` | `/api/public-plans/{planID}/applications` | 登录 Token | `message` | 申请公开 Plan 席位 |
| `PATCH` | `/api/join-applications/{applicationID}` | 登录 Token | `decision` | 房主批准或拒绝申请 |
| `POST` | `/api/plans/{planID}/invites` | 登录 Token | `share_basis_points` | 房主创建一次性邀请链接 |
| `POST` | `/api/invites/preview` | 无 | `token` | 获取邀请链接的有限预览信息 |
| `POST` | `/api/invites/accept` | 登录 Token | `token` | 接受邀请 Token |
| `DELETE` | `/api/plans/{planID}/invites/{inviteID}` | 登录 Token | 无 | 房主撤销待接受邀请 |
| `PATCH` | `/api/plans/{planID}/members/{memberID}` | 登录 Token | `share_basis_points`, `usd_limit_micros` | 房主修改成员份额与美元上限 |
| `DELETE` | `/api/plans/{planID}/members/{memberID}` | 登录 Token | 无 | 房主移除成员或成员主动退出 |

错误明细接口只允许 Plan 的有效成员访问。响应固定包含 `items`、`total`、`page` 和 `page_size`；每条记录包含请求 ID、端点、流式标记、状态码、错误来源、错误代码、错误消息、请求/上游模型、Service Tier、耗时、成员、账号、API Key 名称与前缀以及发生时间。`error_source` 固定为 `request`、`upstream`、`gateway` 或空字符串；空字符串表示结构化错误字段上线前的历史记录。接口不返回请求正文、完整响应体或完整 API Key。

邀请 Token 以 `ss_invite_` 开头，有效期为 7 天，只能由一个用户领取。创建邀请固定返回 `invite` 和 `invite_url`；链接使用 `/#/invite/<token>` fragment，完整 Token 不作为独立 JSON 字段返回，也不会进入服务端请求路径。邀请不绑定邮箱，拿到链接的用户可使用任意有效账号登录或注册后领取。

`allocation_mode` 为 `fixed` 或 `shared`。共享 Plan 可通过 `PATCH /api/plans/{planID}` 单向转换为固定分配：请求固定传 `allocation_mode: "fixed"`，`member_allocations` 为成员 ID 与 `share_basis_points` 的数组；未列出成员按 `0` 处理，重复、非当前有效成员或总份额超过 `10000` 的输入会被拒绝。转换在同一事务中把待接受邀请和公开席位份额保持为 `0`，且不会重置当前 5 小时或 7 天窗口中的历史成员用量。固定 Plan 不能改回共享模式。`fixed` 要求房主、成员、邀请和公开席位份额为 `0..10000`；`shared` 要求这些份额字段严格为 `0`。固定份额为 `0` 的成员可查看 Plan，但不能通过该 Plan 发起请求。

Plan 响应固定包含 `description` 字符串。描述允许为空，最多 2000 个字符；修改名称或描述时只能提交对应的一个字段。`visibility` 为 `private` 或 `public`。公开时席位数为 `1..100`；固定分配模式的每席份额为 `0..10000`，共享模式为 `0`。取消公开时席位数和份额都传 `0`。`decision` 为 `approve` 或 `reject`。批准会按 Plan 的额度方式立即创建成员。

固定分配模式发布公开 Plan、创建邀请和修改成员份额时，有效成员、未过期邀请和未占用公开席位的预留份额总和不能超过 `10000`。共享模式不分配个人份额。

Plan 详情的 `insights.window_usage` 按当前 OpenAI 账号实际返回的 5h/7d 窗口汇总请求数、完整的 `token_usage`、`web_search_calls` 和 `estimated_cost_micros`；`token_usage` 固定包含 Input/Output/Cached/Cache Creation/Image Input/Image Output Token、图片数与总 Token。`insights.member_quotas[].windows[].used_micros` 复用百分比微单位，计算公式为 `max(账号当前已用额度 - 本次 Plan–账号绑定的当前窗口基线, 0) × 成员同期请求费用 ÷ 全部成员同期请求费用`；成员同期请求费用只统计当前绑定代次和对应额度窗口内的 `estimated_cost_micros`。有费用时成员合计约等于扣除基线后的账号用量，可能存在整数向下取整误差；无费用时全部为 `0`。`insights.performance`、`model_usage`、`token_trend` 与 `recent_usage` 默认为最近 24 小时，前端通过同一个 performance 接口统一切换本日、最近 30 分钟、6 小时、12 小时或 24 小时。本日从请求时区的 00:00 开始计算。后三项分别返回按模型汇总的请求/完整 Token 用量/Web Search 调用/账号费用，包含完整 Token、图片和 Web Search 字段的趋势，以及按 Token 排名前 12 位成员的使用趋势；固定时段的趋势粒度依次为 1 分钟、15 分钟、30 分钟和 1 小时，本日根据已过去时长选择相同层级。`member_ranking` 为兼容保留的最近 7 天成员用量排行。`member_rankings` 返回本日、最近 7 天、当前账号 7d 配额周期（存在有效 7d 快照时）以及本次 Plan–账号绑定以来四种固定口径，每项包含准确的 `window_start`、`window_end` 与成员排行。请求中的 `timezone` 用于确定“本日”边界。`estimated_cost_micros` 为兼容保留的字段名，值表示账号计费（micro-USD）：按每次请求的实际模型、服务层级和同 sub2api 的 LiteLLM 模型价格表计算，Responses Web Search 的按次费用会与同次请求的 Token 费用相加。

额度重置机会查询允许绑定账号的有效 Plan 成员调用，消耗重置机会只允许房主调用。查询响应结构固定为：

```json
{
  "available_count": 2,
  "credits": [
    { "expires_at": "2026-08-12T05:09:00Z" },
    { "expires_at": "2026-08-13T02:13:00Z" }
  ],
  "fetched_at": "2026-08-06T10:00:00Z"
}
```

重置会消耗一个 OpenAI `codex_rate_limits` 类型的可用机会，并尝试立即查询最新额度。响应固定包含 `code`、`credit`、`windows_reset`、`quota_refreshed` 和 `signals`；`credit` 没有返回时为 `null`。`quota_refreshed` 为 `false` 表示重置已经成功，但后续额度查询或本地同步失败，客户端不得将其描述为重置失败或提示用户再次重置。同步成功时会强制覆盖同一 `reset_at` 下的账号窗口快照，并以重置后的当前值和同步时间重建该绑定代次的窗口基线，避免重置前用量继续参与成员估算额度。

额度重置投票固定持续两小时，同一 Plan 同时只能有一场进行中或正在执行的投票。固定分配模式仅份额大于 0 的有效成员拥有票权，赞成成员的快照份额合计必须严格大于整个 Plan 的 `5000` 基点；共享模式下所有有效成员一人一票，赞成人数必须严格超过有效成员数的一半。发起人自动投赞成票。达到条件的关键票会原子地把投票锁定为执行中，随后自动消费一次重置机会，不再等待房主确认。成员、份额、额度方式、Plan 状态或账号绑定发生变化会使尚未通过的投票失效；外部消费结果无法确认，或执行记录中断超过 15 分钟时，状态固定为 `outcome_unknown`，服务端不会自动重试。

```json
{
  "code": "rate_limit_reset_credit_redeemed",
  "credit": {
    "id": "credit-id",
    "reset_type": "codex_rate_limits",
    "status": "redeemed",
    "granted_at": "2026-08-01T00:00:00Z",
    "expires_at": "2026-08-12T05:09:00Z",
    "redeem_started_at": "2026-08-06T10:00:00Z",
    "redeemed_at": "2026-08-06T10:00:01Z"
  },
  "windows_reset": 2,
  "quota_refreshed": true,
  "signals": [
    {
      "window_type": "7d",
      "window_start": "2026-08-06T10:00:01Z",
      "reset_at": "2026-08-13T10:00:01Z",
      "account_used_micros": 0
    }
  ]
}
```

成员退出或被移除后，原 API Key 到该 Plan 的路由会被禁用。再次加入会复用原成员记录，但不会自动恢复旧路由。归档会停止网关选路、取消公开状态、撤销待处理邀请并拒绝待处理申请；只有已归档 Plan 可以永久删除。

## 通知中心

| 方法 | 路径 | 鉴权 | 请求体 | 用途 |
|---|---|---|---|---|
| `GET` | `/api/notifications` | 登录 Token | 无 | 返回 `items` 和 `unread_count` |
| `PATCH` | `/api/notifications/{notificationID}` | 登录 Token | `read` | 设置单条通知已读或未读 |
| `POST` | `/api/notifications/read-all` | 登录 Token | 无 | 全部标为已读，返回 `updated_count` |
| `GET` | `/api/admin/overview` | 管理员 Token | 无 | 获取平台资源、最近 24 小时用量和当前运行状态概览 |
| `GET` | `/api/admin/users` | 管理员 Token | 无 | 列出用户及资源数量 |
| `PATCH` | `/api/admin/users/{userID}/status` | 管理员 Token | `status` | 禁用或恢复用户；管理员不能禁用自己 |
| `GET` | `/api/admin/accounts` | 管理员 Token | 无 | 列出全部 OpenAI 账号及绑定关系 |
| `GET` | `/api/admin/accounts/{accountID}` | 管理员 Token | 无 | 获取任意 OpenAI 账号及所有者、绑定 Plan 详情 |
| `PATCH` | `/api/admin/accounts/{accountID}` | 管理员 Token | 账号配置字段 | 修改任意 OpenAI 账号的名称、备注、代理、调度限制、Fast/Flex 策略和状态 |
| `PATCH` | `/api/admin/accounts/{accountID}/status` | 管理员 Token | `status` | 启用或禁用 OpenAI 账号 |
| `POST` | `/api/admin/accounts/{accountID}/oauth/start` | 管理员 Token | 无 | 为任意 OpenAI 账号开始重新授权 |
| `POST` | `/api/admin/accounts/{accountID}/oauth/complete` | 管理员 Token | `state`, `code` | 完成重新授权；只接受相同 ChatGPT Account ID |
| `POST` | `/api/admin/accounts/{accountID}/token/refresh` | 管理员 Token | 无 | 管理员使用现有 refresh token 立即刷新任意单个正常账号的 OAuth 凭据 |
| `GET` | `/api/admin/plans` | 管理员 Token | 无 | 列出全部 Plan 及最近 24 小时用量 |
| `GET` | `/api/admin/plans/{planID}` | 管理员 Token | 无 | 以管理员权限获取任意 Plan 的完整详情 |
| `GET` | `/api/admin/plans/{planID}/performance` | 管理员 Token | `period`, `timezone` | 获取任意 Plan 的性能与用量汇总 |
| `GET` | `/api/admin/plans/{planID}/errors` | 管理员 Token | `period`, `timezone`, `page`, `page_size`, `username` | 获取任意 Plan 的非 2xx 请求明细；可选 `username` 按用户名不区分大小写的包含匹配筛选，空值表示全部，总数和分页使用相同筛选条件 |
| `GET` | `/api/admin/plans/{planID}/audit-events` | 管理员 Token | 无 | 获取任意 Plan 的活动记录 |
| `PATCH` | `/api/admin/plans/{planID}` | 管理员 Token | `name`、`description`，或 `allocation_mode` + `member_allocations`（三种操作只传一种） | 修改名称/描述，或将任意共享 Plan 转为固定分配 |
| `PATCH` | `/api/admin/plans/{planID}/status` | 管理员 Token | `status` | 归档或恢复任意 Plan |
| `DELETE` | `/api/admin/plans/{planID}` | 管理员 Token | 无 | 永久删除任意已归档 Plan |
| `PATCH` | `/api/admin/plans/{planID}/owner` | 管理员 Token | `member_id` | 将任意 Plan 的房主身份转让给有效成员 |
| `PATCH` | `/api/admin/plans/{planID}/account` | 管理员 Token | `account_id` | 为任意 Plan 绑定或改绑其房主拥有的有效 OpenAI 账号 |
| `PATCH` | `/api/admin/plans/{planID}/publication` | 管理员 Token | `visibility`, `public_slots`, `public_share_basis_points` | 修改任意有效 Plan 的公开设置 |
| `POST` | `/api/admin/plans/{planID}/invites` | 管理员 Token | `share_basis_points` | 为任意 Plan 创建一次性邀请链接 |
| `DELETE` | `/api/admin/plans/{planID}/invites/{inviteID}` | 管理员 Token | 无 | 撤销任意 Plan 的待接受邀请 |
| `PATCH` | `/api/admin/plans/{planID}/applications/{applicationID}` | 管理员 Token | `decision` | 批准或拒绝任意 Plan 的公开加入申请 |
| `PATCH` | `/api/admin/plans/{planID}/members/{memberID}` | 管理员 Token | `share_basis_points`, `usd_limit_micros` | 修改任意 Plan 成员的份额与美元上限 |
| `DELETE` | `/api/admin/plans/{planID}/members/{memberID}` | 管理员 Token | 无 | 从任意 Plan 移除成员 |
| `POST` | `/api/admin/plans/{planID}/quota/refresh` | 管理员 Token | 无 | 查询并更新任意 Plan 的账号额度窗口 |
| `GET` | `/api/admin/plans/{planID}/quota/reset-credits` | 管理员 Token | 无 | 查询任意 Plan 的 Codex 额度重置机会 |
| `POST` | `/api/admin/plans/{planID}/quota/reset` | 管理员 Token | 无 | 消耗任意 Plan 的一次 Codex 额度重置机会 |
| `GET` | `/api/admin/keys` | 管理员 Token | 无 | 列出全部 API Key 元数据 |
| `DELETE` | `/api/admin/keys/{keyID}` | 管理员 Token | 无 | 吊销 API Key |

管理员 Plan 接口复用房主业务约束，但不会把管理员写入 Plan 成员表，也不会让管理员的 API Key 获得该 Plan 的路由资格。涉及 Plan 变更和账号重新授权的审计事件使用真实管理员作为 `actor_user_id`；资源归属校验、账号凭据加密关联数据仍使用实际 `owner_user_id`。

`GET /api/admin/overview` 固定包含 `runtime`：`collected_at`、`cpu`、`memory`、`database`、`goroutines`、`jobs_status` 和 `jobs`。资源及任务状态使用 `healthy`、`warning`、`critical`、`pending`、`disabled` 或 `unavailable`；CPU 和内存按照 API 容器 cgroup 限额计算，CPU 使用率是后台按固定 5 秒窗口采样的最近结果，首个窗口完成前或运行环境未提供可计算限额时明确返回 `unavailable`。数据库部分返回 `open_connections`、`active_connections`、`idle_connections`、累计等待获取连接的 `waiting_requests` 和 `max_connections`。后台任务记录资源清理、Token 自动刷新和 Codex 版本同步在当前 API 进程内的最近运行、成功、错误、耗时与结果；进程重启后由各任务首次执行重新建立状态，不保存历史趋势。

## 用户 API Key

| 方法 | 路径 | 鉴权 | 请求体 | 用途 |
|---|---|---|---|---|
| `POST` | `/api/keys` | 登录 Token | `name`, `strategy`, `routes`, `fast_policy` | 创建用户级 API Key |
| `PATCH` | `/api/keys/{keyID}` | 登录 Token | `name`, `strategy`, `routes`, `fast_policy` | 修改 Key 名称、路由与 Fast/Flex 策略 |
| `GET` | `/api/keys` | 登录 Token | 无 | 列出当前用户的 API Key |
| `DELETE` | `/api/keys/{keyID}` | 登录 Token | 无 | 吊销当前用户的 API Key |

`strategy` 为 `priority` 或 `balanced`。`routes` 至少包含一项，每项结构为 `plan_id`, `priority`, `enabled`；只能绑定当前用户仍是有效成员的 Plan。`fast_policy` 使用与账号相同的固定规则结构，最多 50 条，但 Key 只属于当前用户，因此每条规则的 `user_ids` 必须为空数组。账号规则优先；只有账号规则为空、未命中或透传时才执行 Key 规则。创建接口返回 `api_key` 元数据和完整的 `sk-sharesub-...` 密钥，列表接口返回包含 `fast_policy` 的 Key 元数据与固定的密钥可用性字段。

## Codex 网关

| 方法 | 路径 | 鉴权 | 用途 |
|---|---|---|---|
| `GET` | `/v1/models` | 用户 API Key | 列出支持配置的 Codex 模型；携带 `client_version` 时返回实时 Codex manifest |
| `GET` | `/models` | 用户 API Key | 不带 `/v1` 的模型列表与 Codex manifest 兼容入口 |
| `GET` | `/backend-api/codex/models` | 用户 API Key | 转发实时 Codex models manifest |
| `GET` | `/v1/responses` | 用户 API Key | Upgrade 到 Responses WebSocket v2 |
| `GET` | `/responses` | 用户 API Key | 不带 `/v1` 的 Responses WebSocket v2 兼容入口 |
| `GET` | `/backend-api/codex/responses` | 用户 API Key | Codex Responses WebSocket v2 兼容入口 |
| `POST` | `/v1/responses` | 用户 API Key | 转发 OpenAI Responses 请求 |
| `POST` | `/v1/responses/compact` | 用户 API Key | 请求远程上下文压缩 |
| `POST` | `/responses` | 用户 API Key | 不带 `/v1` 的 Responses 兼容入口 |
| `POST` | `/responses/compact` | 用户 API Key | 不带 `/v1` 的 compact 兼容入口 |
| `POST` | `/backend-api/codex/responses` | 用户 API Key | 转发 Codex Responses 请求 |
| `POST` | `/backend-api/codex/responses/compact` | 用户 API Key | Codex compact 兼容入口 |
| `POST` | `/v1/alpha/search` | 用户 API Key | 转发 Codex 独立联网检索请求 |
| `POST` | `/alpha/search` | 用户 API Key | 不带 `/v1` 的独立联网检索兼容入口 |
| `POST` | `/backend-api/codex/alpha/search` | 用户 API Key | Codex SearchClient 直接兼容入口 |
| `POST` | `/v1/images/generations` | 用户 API Key | 使用 `gpt-image-*` 模型生成图片 |
| `POST` | `/v1/images/edits` | 用户 API Key | 使用 JSON 图片 URL 或 multipart 图片与 mask 编辑图片 |
| `POST` | `/images/generations` | 用户 API Key | 不带 `/v1` 的图片生成兼容入口 |
| `POST` | `/images/edits` | 用户 API Key | 不带 `/v1` 的图片编辑兼容入口 |

Responses 与图片端点的请求体上限为 256 MiB；纯文本 Alpha Search 端点的请求体上限为 32 MiB。`priority` 按数字从小到大选路，并在请求发出前跳过不可用路由；`balanced` 在固定分配模式按当前成员消耗占个人份额的比例选择，在共享模式按账号总额度使用比例选择。Responses 上游明确返回 `429` 或 `529` 时最多切换 3 个账号；models manifest 在连接失败或上游返回 `401`、`429`、`5xx` 时最多切换 3 个账号。Alpha Search 请求体必须包含固定字符串字段 `model`，其余 SearchClient 字段按原协议转发；成功的 2xx 响应计为一次 Web Search，非 2xx 不计费。

三个非 compact Responses 路径的 `GET` 请求必须执行 WebSocket Upgrade，并在握手中使用用户 API Key。首个 `response.create` 选定 Plan 和 ChatGPT 账号后，整条连接固定该 API Key、Plan、成员、账号和账号绑定代次，并复用同一条 ChatGPT Codex 上游 WebSocket；同一连接一次只允许一个执行中的 response。仅首轮在尚未向客户端发送任何上游帧时，上游握手 `429` 或明确的 rate/usage/quota error 才允许换号，最多切换 3 次；收到任一下行帧后、客户端已发送 `response.cancel` 后以及后续 turn 均不换号、不重放。每个 turn 开始前重新校验固定绑定与账号/成员额度，并重新获取账号并发槽、计入 RPM；终止事件后立即释放槽位，轮间空闲不占账号业务并发。固定账号在后续 turn 不可用时以 WebSocket `1013` 要求客户端重连。每个终止 turn 独立记录 usage 和性能指标。账号独立代理优先于 `SHARESUB_OUTBOUND_PROXY`，代理失败不会回退直连。默认首包超时 30 秒、轮间空闲超时 5 分钟、会话上限 1 小时，并在单实例内限制每个用户 API Key 最多 64 条连接。

固定分配模式分别计算成员在账号 5 小时和 7 天窗口内的估算用量：`max(账号当前已用额度 - 本次 Plan–账号绑定的当前窗口基线, 0) × 成员同期请求费用 ÷ 全部成员同期请求费用`。同期请求费用只统计当前绑定代次和对应额度窗口内的 `estimated_cost_micros`。候选成员份额为 0，或任一窗口的估算用量达到个人份额后不可用；共享模式不限制个人用量，但账号任一有效窗口达到 100% 后不可用。所有候选都不可用时返回 `429 quota_exhausted`；没有有效路由时返回 `503 no_route_available`。只有完整额度响应头会更新额度快照；额度头缺失不会篡改或拦截上游成功响应。指标记录状态码、TTFT、总耗时、终止事件中的 Input/Output/Cached/Image Token、图片数量与关联成员，不记录请求或响应内容。图片按张计费，1K、2K、4K 每张默认分别为 134000、201000、268000 micro-USD。网关按第一张完成图片的上报尺寸确定本次请求的计费档位。上游未返回尺寸时，原生图片接口按 2K 计费，走 Responses 工具的图片接口沿用请求尺寸。无法识别的尺寸按 2K 计费。

### 图片生成与编辑

不指定 `model` 时使用 `gpt-image-2`。要调用 GPT Image 2.6，请在 `POST /v1/images/generations` 中传入完整模型名。例如，以下 JSON 请求使用 Flare 生成一张图片。

```json
{
  "model": "gpt-image-2.6-flare",
  "prompt": "画一张雨后山谷的水彩插画",
  "size": "1024x1024",
  "quality": "high",
  "complexity": "medium"
}
```

原生图片模型还包括 `gpt-image-2.6-sunburst`、`gpt-image-2.5-flare` 和 `gpt-image-2.5-sunburst`。可用性取决于 Plan 绑定的上游账号。`image2.6` 不是有效的模型名。

- `/v1/images/generations` 可带参考图。`/v1/images/edits` 必须提供原图。JSON 使用 `"images": [{"image_url": "https://example.org/input.png"}]`，也可以传 data URL。`mask` 和 `markup` 各使用一个 `{"image_url": "..."}` 对象，需要同时提供原图。
- multipart 请求可用 `image` 或重复的 `image[]` 上传原图，`mask` 和 `markup` 使用同名文件字段。单个字段上限为 20 MiB。
- 原生图片请求支持 `input_fidelity` 和 `markup`。GIF 可指定 `frame_count`、`frame_duration_ms`，SVG 可指定 `svg.model` 和 `svg.reasoning.effort`。
- 默认返回 JSON，图片位于 `data[].b64_json`。`response_format: "url"` 返回内联 data URL。`stream: true` 返回 SSE，生成和编辑的完成事件分别为 `image_generation.completed` 和 `image_edit.completed`。
- `size` 和 `quality` 表示请求的尺寸和画质。上游可能返回不同的值。网关按原样传递图片内容，不会因档位变化重试。
- 返回的 `model`、`size`、`quality` 来自上游图片结果。上游未提供模型名时，`model` 为空字符串。未上报的尺寸和画质省略。JSON 顶层描述第一张图，各张图的参数见 `data[]`。原生图片接口优先使用每张图单独上报的值，其余字段沿用上游提供的公共值。SSE 按每张图的完成事件返回。

## 常见错误码

| HTTP 状态 | 错误码 | 含义 |
|---|---|---|
| `400` | `invalid_json` | JSON 格式错误、包含未知字段或不是单个对象 |
| `400` | `invalid_input` | 输入值不符合业务约束 |
| `401` | `unauthorized` | Token 缺失、格式错误、过期或已吊销 |
| `403` | `forbidden` | 当前用户无权执行该操作 |
| `404` | `not_found` | 目标不存在或不可见 |
| `409` | `conflict` | 数据状态冲突 |
| `409` | `share_exceeded` | 方案已分配份额超过 100% |
| `413` | `request_too_large` | Responses/图片请求体超过 256 MiB，或 Alpha Search 请求体超过 32 MiB |
| `429` | `quota_exhausted` | 固定分配的成员份额或共享使用的账号总额度已耗尽 |
| `429` | `account_concurrency_limited` | 当前账号已达到最大并发请求数 |
| `429` | `account_rate_limited` | 当前账号已达到 RPM 上限 |
| `409` | `public_plan_full` | 公开 Plan 的固定席位已满 |
| `502` | `upstream_unavailable` | OpenAI 上游请求失败 |
| `503` | `account_unavailable` | 绑定账号不可用或刷新 Token 失败 |
| `503` | `no_route_available` | API Key 没有仍然有效的 Plan 路由 |

### 成员美元额度上限

成员响应固定包含 `usd_limit_micros: number | null`。`null` 表示不限制美元额度，正整数表示微美元（1 美元 = 1,000,000 微美元），最大值为 `9007199254740991`；零和负数无效。成员编辑接口同时提交份额和美元上限，`null` 可取消金额限制。旧的仅提交份额请求将美元上限设为 `null`。

已有成员、新建 Plan 的房主以及通过邀请或公开申请加入的成员默认均为 `null`，重新加入也恢复为 `null`；不按账号类型或份额自动分配金额。房主和管理员可修改，普通成员只读。修改记录在成员额度审计事件中。

美元用量沿用网关估算成本口径，按当前 Plan、成员、绑定账号及绑定代次，在账号当前 `7d` 窗口中累计全部 API Key 的请求成本。统计起点取七天窗口开始时间和该绑定代次七天窗口基线的 `accounting_started_at` 两者中的较晚时间。金额修改不会清除本窗口历史用量；5 小时窗口重置不会重置美元用量，账号 7 天窗口切换后重新累计。官方额度重置同步成功后，即使七天窗口时间不变，也从新的记账基线开始累计，不再计入重置前的用量，配置的美元上限保持不变。使用当前已有七天额度快照确定窗口。

请求前执行现有账号限制、固定份额限制和美元限制，任一达到即跳过该 Plan；无其他可用路由时沿用 `quota_exhausted`。共享模式没有个人百分比限制，但也可手动设置美元上限。取消美元限制不取消其他限制，固定模式的 0% 成员仍仅查看。HTTP 请求及 WebSocket 后续轮次使用同一额度检查。成本在请求完成后记账，已经放行的并发或流式请求不会被中途终止，因此最后一批请求可能超过配置金额。

## Plan 并发

- `GET /api/plans/{planID}/concurrency`：有效 Plan 成员读取当前绑定账号的近 24 小时分钟历史、当前用户占用和分配规则。分钟边界对齐，包含当前未结束分钟。没有历史时仍返回完整时间轴，`observed_seconds=0` 的点表示尚未采集。
- `PUT /api/plans/{planID}/concurrency`：仅当前房主修改有效 Plan 的并发分配，输入为完整 `ConcurrencyPolicy`，返回 `{"updated":true}`。必须提交全部有效成员且每个用户只能出现一次；成员集合变化返回 `409 conflict`，需刷新后重新编辑。
- 管理员对应接口为 `GET/PUT /api/admin/plans/{planID}/concurrency`，具有相同契约，审计保留管理员身份。

`ConcurrencyPolicy` 固定字段为 `enabled`（boolean）和 `members`（数组）；每个成员包含 `user_id`、`username`、`base_limit`、`max_concurrency`。保存时以 `user_id` 识别成员，用户名以服务端用户资料为准。两个数值均为 0–100 的整数，非零个人上限不能小于基础名额。个人上限 0 跟随账号上限；成员分配关闭时不执行成员限制。开启需要账号总上限大于 0，且足以覆盖所有基础名额，否则返回 `400 concurrency_configuration_invalid`。

GET 返回固定字段：

| 字段 | 含义 |
|---|---|
| `account_id` | 当前绑定账号 ID；未绑定时为空字符串 |
| `account_max` | 当前账号总并发上限，0 为不限制 |
| `policy` | 上述分配配置 |
| `current` / `peak` | 当前网关请求并发 / 返回时间范围内已采集的最高网关总并发 |
| `updated_at` | 当前快照时间 |
| `points` | 按时间升序的分钟数组：`bucket_start`、`observed_seconds`、`average`、`peak` |
| `members` | 成员时间序列：`user_id`、`username`、`current`、`average`（与 `points` 等长、同索引的平均并发数组） |

历史中有占用的已退出成员仍可出现在时间序列中；分配配置仅列出当前有效成员。所有时刻使用 RFC 3339，分钟以 UTC 对齐，前端按本地时区显示。平均值可以是小数，`observed_seconds=0` 时 `average=0` 是数值占位，图表应显示采集空白而非零并发。账号上限是当前配置，不代表历史上限。

网关成员个人上限或共享池满时返回 `429 member_concurrency_limited`，账号总上限满仍返回 `429 account_concurrency_limited`；HTTP 路由继续使用现有其他候选 Plan 选择逻辑。WebSocket 后续轮次保持已绑定路由，容量不足以可重试关闭码 1013 结束连接。RPM 控制保持独立，不使用按时间补充的令牌桶代替并发归还。

### Codex STATE（固定出口实验功能）

账号响应和账号配置输入新增固定布尔字段 `state_enabled`，默认 `false`。
新账号保存输入值，重新授权保留开关但撤销已有票据。

| 方法 | 路径 | 权限 | 行为 |
| --- | --- | --- | --- |
| GET | `/api/accounts/{accountID}/state` | 账号所有者或管理员 | 查看运行状态 |
| POST | `/api/accounts/{accountID}/state/refresh` | 账号所有者或管理员 | 提前重新验证可用票据；不绕过失败冷却；返回运行状态 |

固定响应：`{enabled: boolean, supported: boolean, models: [{model: string, status: "pending" | "ready" | "unavailable", result: string, expires_at: string | null, next_attempt_at: string, attempts: number}]}`。
`models` 始终为数组；时间为 RFC3339，`attempts` 为该模型任务累计采集轮数。`result` 是脱敏原因码，见 STATE 运行文档及前端标签映射。不会返回票据、密文、代理密码、指纹或 OAuth 凭据。

当前仅普通 HTTP Responses 使用 STATE；无票据继续普通转发。详细流程、探测额度消耗和 WS 边界见 `codex-state-integration.md`。
