# API v2 接入

业务入口为 `/api/v2`，契约版本为 `2.0.0`。程序发行版本由根 `package.json` 单独维护。字段、类型、权限、参数上限和状态码以 [OpenAPI 3.0.4](../api/openapi.json) 为准；本页说明通用调用与恢复流程。

## 入口与在线文档

在“设置 → API”开启外部 API，或在节点本机执行：

```bash
sudo /opt/opsd/bin/opsd api --enabled=true
export OPSD_URL='http://127.0.0.1:65533'
export OPSD_API_URL="$OPSD_URL/api/v2"
export OPSD_API_TOKEN='生成的令牌'
curl -fsS "$OPSD_API_URL/" -H "Authorization: Bearer $OPSD_API_TOKEN"
```

`GET /` 返回 API／程序／前端版本、构建提交与协议契约信息、入口节点 ID、当前调用身份、授权及文档地址。API 和网页共用 Web 地址，分别启停；两者均关闭时释放监听。成员通信、本机 Socket 和已受理操作独立继续。

`/api/v2/docs` 提供 Swagger UI；完整规范 `/api/v2/openapi.json` 和业务接口要求有效会话或 Bearer。页面使用随程序分发的 `swagger-ui-dist@5.34.1`，关闭外部校验和持久授权。已有管理员会话自动使用同源 Cookie，写入自动附加 CSRF；也可在页面填写 Bearer 令牌。令牌保存在当前页面内存，刷新后重新填写。请求键与版本条件由调用者明确填写，文档不会自动换键重发。

## 认证与权限

请求包含 `Authorization` 时始终使用 Bearer；无效 Bearer 返回错误，不切换为同一浏览器的 Cookie。每个外部请求向令牌所属节点核验一次，请求内复用核验结果。失效、停用、过期、撤销或重新生成的旧令牌返回 401，附适用的 `WWW-Authenticate`；权限不足为 403，所属节点不可达为 503。

| 模块 | read | manage |
|---|---|---|
| `monitoring` | 当前指标、历史与指标导出 | — |
| `nodes` | 基础信息 | 修改名称 |
| `containers` | 详情、状态、日志 | 启停、重启、镜像更新 |
| `firewall` | 保存配置、运行状态 | 变更、安装、确认与恢复 |
| `databases` | 已登记集群、业务资源 | 业务库、账号、授权与代理同步 |
| `tasks` | 元数据、状态与运行记录 | 脚本定义、保存、启停、执行及处置 |
| `compose` | 项目、状态与执行记录 | 登记、拉取、启停、重建与更新 |

manage 包含 read。节点／地域权限按当前有效成员归属核验，数据库使用稳定集群 ID。`tasks.manage` 可以执行任意 root Shell，创建令牌时须明确选择，普通模板默认不包含。已有令牌保留原授权，新增模块不自动授予。

账号、令牌管理、连接与实例登记、接入码、成员撤销、全局互信、OPSD 共享数据、主备管理节点、协调权转交、主题和 root 终端要求管理员会话。每个操作的具体身份与权限声明在 OpenAPI 的 `security`、`x-opsd-access` 中；缺少规则默认拒绝。操作详情、日志和后续处置继承原操作模块及资源权限。

管理员会话读取 `GET /nodes` 时，节点列表立即返回已有权限结果。`?source_capabilities=<节点 ID>` 等待指定节点的能力查询，`?source_capabilities=all` 等待全部在线节点。`source_capabilities` 给出目标授予当前入口的有效能力。空数组表示无显式能力，字段缺失表示权限状态未取得。每次写入由目标节点核验来源权限。

### 管理员会话

下面命令使用 `jq`。将登录地址、用户名和密码换成当前节点配置：

```bash
curl -fsS -c cookies.txt "$OPSD_API_URL/auth/sessions" \
  -H 'Content-Type: application/json' \
  --data '{"entrance":"/signin","username":"admin","password":"当前密码"}'
curl -fsS -b cookies.txt "$OPSD_API_URL/auth/sessions/current" > session.json
export OPSD_CSRF=$(jq -r .csrf_token session.json)
curl -fsS -b cookies.txt "$OPSD_API_URL/auth/sessions"
```

登录成功为 `201 + Set-Cookie`。Cookie 名包含所属节点 ID，客户端保存服务端返回的完整 Cookie；浏览器使用 `credentials: 'same-origin'`，不读取 HttpOnly 值。会话写入同时要求同源 `Origin` 和 `X-CSRF-Token`。退出使用 `DELETE /auth/sessions/current`；撤销其他会话使用 `DELETE /auth/sessions/{session_id}`。账号修改保留当前密码检查及原有会话撤销行为。

HTTPS 请求的会话 Cookie 带 `Secure`。由反向代理终止 TLS 时，在节点服务的环境中设置 `OPSD_TRUSTED_PROXY_IP` 为代理连接 OPSD 时的单个源 IP。代理须保留原始 `Host`，并用实际请求协议覆盖 `X-Forwarded-Proto`。同源校验与 Cookie 使用同一协议判断。直连 HTTP 沿用 HTTP 会话。

## HTTP 类型、错误与并发

GET 保持只读，可采集当前状态。配置与运行状态使用独立资源；PUT 提交完整可写定义，PATCH 使用 `application/merge-patch+json`。省略字段默认保持原值，数组整体替换，`null` 只允许移除声明为可空或可省略的字段；删除必填字段返回 422。ID、观测时间和运行字段不进入写入类型，未知字段被拒绝。时间使用 RFC3339 UTC，ID 为不透明字符串。

节点配置 PATCH 提交不同的主地址且省略 `address_mode` 时，按 `manual` 保存。显式提交 `auto` 和不同的主地址返回 422。通信端点支持 `tcp://host:port`、带方括号的 IPv6 和兼容 WebSocket 的 HTTP URL。备用端点通过 `endpoints` 整体替换，最多 7 项，提交空数组可清空。变更主地址或备用端点后，去重合计超过 8 个时拒绝写入。已有配置中的备用列表可完整读取。生成签名成员记录和接入种子列表时，以主地址为首，按原顺序追加去重后的备用端点，取前 8 个，第 9 个起从公布结果省略。

`POST /enrollment-tokens` 返回种子主地址 `peer_address`。存在备用端点时响应附带有序 `peer_addresses`，客户端可选择其中一个地址，与原 `peer_public_key` 及接入码一起交给安装器。使用单地址的客户端继续读取 `peer_address`。严格校验响应的客户端需更新到包含可选字段 `peer_addresses` 的 OpenAPI 规范。

成功状态：同步完成为 200，创建为 `201 + Location`，持久受理异步执行为 `202 + Operation + Location`，无正文完成为 204。202 只证明已持久受理，最终结果通过原 Operation 的 `state` 读取。确认、恢复、取消等决定持久保存后返回 `200 + Operation`。

错误媒体类型为 `application/problem+json`，例如：

```json
{
  "type": "urn:opsd:problem:validation_failed",
  "title": "请求字段无效",
  "status": 422,
  "detail": "请修改标出的字段",
  "instance": "urn:opsd:request:请求ID",
  "code": "validation_failed",
  "request_id": "请求ID",
  "errors": [{"location":"body","pointer":"/name","code":"required","message":"名称不能为空"}]
}
```

| 状态码 | 含义及处理 |
|---|---|
| 400 | 语法、JSON、参数编码或游标错误 |
| 401／403 | 核对身份、权限及会话 CSRF |
| 404／405／406 | 资源不存在、方法不支持或响应格式不支持；405 附 `Allow` |
| 409 | 业务冲突、同键异参或当前状态不允许；读取原记录后处理 |
| 412／428 | 版本已变化／缺少并发条件；重新读取，人工合并后提交 |
| 413／415／422 | 正文过大、请求媒体类型错误或字段／业务约束错误 |
| 429 | 已有容量或频率限制；遵守适用的 `Retry-After` |
| 500／503／504 | 内部错误、节点或依赖不可用、处理结果未知或上游超时 |

失败操作本身仍是可读取资源，查询返回 200，其 `error` 为领域故障；故障代码由执行模块定义，`request_id` 可省略。HTTP 错误使用 Problem 中的请求 ID。所有响应携带 `X-Request-ID`，与 Problem 和 HTTP 日志关联。日志记录方法、路由模板、身份、目标、状态和耗时，不记录秘密、正文、原始脚本或终端票据 URL。

### 条件更新

节点等资源的 GET 返回强 `ETag`。更新或删除发送原 GET 的 `If-Match`；创建已知 ID 的定义发送 `If-None-Match: *`。ETag 是不透明配置标签，直接使用原响应值。

下面先读取节点配置标签，再受理改名：

```bash
export OPSD_NODE_ID='目标节点ID'
curl -fsS -D headers.txt "$OPSD_API_URL/nodes/$OPSD_NODE_ID" \
  -H "Authorization: Bearer $OPSD_API_TOKEN" > node.json
etag=$(awk 'tolower($1)=="etag:" {sub(/\r$/, "", $2); print $2}' headers.txt)
curl -fsS -X PATCH "$OPSD_API_URL/nodes/$OPSD_NODE_ID" \
  -H "Authorization: Bearer $OPSD_API_TOKEN" -H "If-Match: $etag" \
  -H 'Content-Type: application/merge-patch+json' \
  -H 'Idempotency-Key: rename-20261110-1' --data '{"name":"东京节点"}'
```

条件在所属节点核验。异步受理固定预期版本，执行时再次核对；受理后发生冲突写入原操作，不改变此前 202 的含义。`/actions`、`/changes` 和协调权转交使用请求模型中的 `expected_revision`，`/shared-storage/consoles` 使用正文中的 `revision`；其余资源 CRUD 使用 HTTP 条件头。

## 分页与部分结果

资源集合使用 `items`、可选 `next_cursor`，默认 50、最多 100 条。先授权、筛选，再排序、分页及汇总；空集合为 `[]`。普通资源按稳定 ID，操作按 `created_at`、ID 降序；`queue_sequence` 单独表示目标受理顺序。

```bash
curl -fsS "$OPSD_API_URL/operations?node_id=$OPSD_NODE_ID&limit=50" \
  -H "Authorization: Bearer $OPSD_API_TOKEN" > page.json
cursor=$(jq -r '.next_cursor // empty' page.json)
curl -fsS --get "$OPSD_API_URL/operations" \
  -H "Authorization: Bearer $OPSD_API_TOKEN" \
  --data-urlencode "node_id=$OPSD_NODE_ID" --data-urlencode 'limit=50' \
  --data-urlencode "cursor=$cursor"
```

只有存在 `next_cursor` 才继续。后续页保持路径、筛选、页大小和身份不变。游标绑定查询与授权范围；令牌版本或地域范围变化后重新查询。跨节点游标仅推进已返回项目，不可用节点保留位置。部分失败时有效数据与 `read`／`unavailable` 一并返回；没有可用结果且无法完成请求返回 503。读取缓存、离线历史和待同步结果以各响应的状态及时间区分。

规则数组等有业务顺序的完整定义不分页。原 `/monitoring/history` 已进入废弃流程，P0/P1 继续保留最近七天，支持 `node_ids`、`from`／`to`、`group_by=node` 或 `range=24h|7d`；历史存储不可用时返回 503。秒级归档使用下文 `/monitoring/series`，P3 将其设为唯一历史入口并删除旧入口。当前监控的缺值保留为空，汇总只计算有效读数。

## 幂等、异步操作与未知结果

进入持久队列及同步创建的写入要求 `Idempotency-Key`，格式为 1～128 位字母、数字、`.`、`_`、`:` 或 `-`。作用范围是稳定调用身份、所属目标和请求键。Bearer 身份由令牌所属节点与 ID 派生；管理员身份由账号所属节点与账号 ID 派生，重新登录保持不变，各节点的独立管理员是不同身份。

同键同参读取原记录，同键异参返回 409。重复请求先查询原回执，再判断当前版本；同步创建与回执在所属 SQLite 同一事务提交，异步写入复用原队列。调用方保存请求键、目标、原参数和版本条件。首次响应中的 `Location` 指向原资源或 Operation。

```bash
export OPSD_REQUEST_KEY='rename-20261110-1'
curl -fsS --get "$OPSD_API_URL/requests/$OPSD_REQUEST_KEY" \
  -H "Authorization: Bearer $OPSD_API_TOKEN" --data-urlencode "node_id=$OPSD_NODE_ID"
curl -fsS "$OPSD_API_URL/operations/原操作ID" -H "Authorization: Bearer $OPSD_API_TOKEN"
```

回执返回 `state`、`resource_url`，异步写入另有 `operation_id`；按返回地址继续读取。秘密只在首次生成响应展示，持久化仍只保存摘要。丢失令牌或接入码首次响应后，同键请求返回 `409 secret_unavailable` 及资源地址；查询回执含 `secret_unavailable: true`，由管理员显式重新生成或撤销后重新创建。

错误可包含 `operation_id` 和 `outcome: not_accepted|unknown`。网络中断、超时或 `unknown` 时先查询原请求、原操作或目标现状。暂时 404 不能证明原请求永远不会受理；保持原键，不自动换键再执行。离线目标不排队等待未来上线；已经受理的操作在入口退出、令牌撤销或共享数据库不可用时继续。

待处理操作使用 `GET /operations?pending=true`，详情与日志位于 `/operations/{id}`、`/operations/{id}/logs`。步骤状态 `intent` 表示已保存发送意图，实际结果继续读取原步骤。确认、重新处理、接受现状、取消统一为：

```bash
curl -fsS -X POST "$OPSD_API_URL/operations/原操作ID/actions" \
  -H "Authorization: Bearer $OPSD_API_TOKEN" -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: cancel-20261110-1' \
  --data '{"action":"cancel","expected_revision":1}'
```

revision 使用刚读取的原操作版本；`resolve` 按模型提供 `accept_current`。未知 Shell、容器或 Compose 步骤保持原恢复契约，不因请求重试重放。防火墙确认期限和定向恢复继续由原操作管理。

新 Operation 持久返回 `action`、受理时 `target_name`、`resource` 和 `supports_logs`，列表、详情及原请求键查询使用相同记录；旧记录缺值保持未知。容器 `resource` 包含 `node_id/engine_id/id`。日志能力为 false 时跳过日志请求；不支持返回 `422 logs_unsupported`，读取失败返回 `503 logs_read_failed`，成功空日志返回正常分页结构。日志读取故障保留业务操作的原状态。

`status.state/error` 为最近实际服务结果，`status.read` 为读取进度和故障；冷缓存服务状态为 `unknown`。`read.data_at` 为数据采集时间，`read.attempted_at` 为尝试时间，外层 `checked_at` 为响应生成时间。旧数据过期保留读取错误、超时或离线状态。

## 任务、Compose 与数据库

`GET /tasks`、`GET /nodes/{node_id}/tasks/{task_id}` 只提供元数据、状态和记录，不返回脚本。`GET/PUT …/{task_id}/definition` 要求 `tasks.manage`；PUT 提交完整 `name`、`schedule`、`timezone`、`script`、`directory`、`enabled`，并发送条件头和请求键。

```bash
curl -fsS -X PUT "$OPSD_API_URL/nodes/$OPSD_NODE_ID/tasks/check/definition" \
  -H "Authorization: Bearer $OPSD_API_TOKEN" -H 'Content-Type: application/json' \
  -H 'If-None-Match: *' -H 'Idempotency-Key: task-definition-1' \
  --data '{"name":"检查","schedule":"30 2 * * *","timezone":"Asia/Shanghai","script":"printf ok","directory":"/tmp","enabled":false}'
```

任务使用五字段 cron 和 IANA 时区；脚本经 `/bin/bash -lc` 执行。重启只注册未来计划，错过不补跑。同任务禁止重入，每节点最多八个未结束任务。`POST/GET …/{task_id}/executions` 执行或读取记录，执行正文发送当前任务 `expected_revision`。执行记录由所属节点按任务与 `task_run` 过滤，按 `created_at`、ID 降序查询当前页；游标绑定任务、查询条件和授权范围，旧 ID 游标返回 400 后重新读取首页。取消通过原 Operation；日志 `data` 为 Base64，使用 `next_offset`、`has_more` 继续，每批最多 64 KiB、总保存最多 16 MiB，`truncated` 表示达到上限。

Compose 集合为 `/compose-projects`，详情位于 `/nodes/{node_id}/engines/{engine_id}/compose-projects/{project_id}`。单项 `GET /registration` 读取已登记配置和 ETag，`PUT /registration` 首次使用 `If-None-Match: *`、替换使用原登记的 `If-Match`，并提供请求键。`POST /actions` 发送 `action`、`expected_revision` 和请求键。定义文件内容参与动作版本核验；执行前再次检查实际项目，配置编辑继续使用 SSH。容器详情、日志与动作采用相同节点／Engine／完整容器 ID 归属。

容器 `POST /actions` 中，`kill` 对运行中的容器发送 `SIGKILL`，`remove` 仅删除 `created`、`exited` 或 `dead` 容器，保留挂载卷和绑定目录。两者都需要 `expected_revision` 和 `Idempotency-Key`。受管容器返回 `403`，原 ID 在受理前已消失返回 `404`。删除发送后，由同一 Engine 确认原 ID 已消失时操作完成。应答丢失时用原请求键查回执，原操作的 `recover` 只读回状态。

数据库定义位于 `/database-clusters`，配置详情与 `/{id}/status` 分类运行读取分开；`POST /{id}/changes` 提交业务变更，`/{id}/backups` 读取备份。连接凭据留在所属节点，Galera 变更执行一次，各代理保留独立持久结果。部分完成读取原操作后显式处理；其他待应用差异保留。系统及已登记服务账号继续受保护。

数据库创建与接入要求管理员会话。`POST /database-clusters/discovery` 只读发现实例并按实际 Galera 身份归组，缺失凭据通过 `credentials` 按实例补充；扫描和预览均不登记实例。`POST /database-clusters/deployment-previews` 的 `mode` 为 `create/import/members/proxy`，返回环境、Docker 与防火墙变更、阻断原因及有效期。确认时将预览的 `coordinator/token/revision` 和原请求键提交到 `/database-clusters/deployments`、`/{id}/members/actions` 或 `/{id}/proxies/actions`，返回 `202 + Operation`。任务沿用原操作查询、排队取消和重新处理入口；已完成成员保留，版本或环境变化后重新预览。

`GET /database-clusters/{id}/proxy-routing` 返回受管策略和各代理本机排序、应用状态及采集时间。`POST …/proxy-routing/previews` 发送 `expected_revision/enabled/automatic` 和可选 `backends`，首次从实际数据库地址与代理配置导入，返回完整策略、目标动作及差异；`POST …/proxy-routing/actions` 原样提交预览并附请求键。版本、连接配置或指纹变化时重新预览；未知应答查询原请求键和 Operation。首次接管要求全部有效成员支持 `proxy_routing_version=1`，代理所属节点可独立于数据库成员。

已接管的代理可沿用策略并传入 `pool_limits`，每项填写 `node_id`、`instance_id` 和 `max_connections`。共享集群可按给定顺序预览部分代理。响应 `capacity` 按物理后端列出当前需求、目标需求、实读上限、超额和读取耗时。`allowed=false` 时可查看对应的超限或未知原因。提交后，协调节点在发出代理写入前重新读取。暂停时从原操作读取原因，条件恢复后可重新处理原操作。

`GET /nodes/{node_id}/firewall/adoption` 返回当前配置、版本和指纹；既有防火墙 actions 接口使用 `action=adopt_current`、`expected_revision` 和预览 `fingerprint` 接纳当前配置。操作重新读取现场后保存两端确认状态，预览后变化返回冲突。节点配置的只读 `network_error` 报告监听不匹配；需要更改监听的更新返回 `restart_required`。

## 主题上传、SSE 与终端

主题管理要求管理员会话。JSON 仓库安装与 ZIP 原始字节上传共用 `POST /console/theme-installations`：

```bash
curl -fsS -b cookies.txt "$OPSD_API_URL/console/theme-installations" \
  -H "Origin: $OPSD_URL" -H "X-CSRF-Token: $OPSD_CSRF" \
  -H 'Content-Type: application/zip' -H 'Idempotency-Key: theme-upload-1' \
  --data-binary @opsd-theme.zip
```

主题 ZIP 格式版本为 1，API 版本为 2；旧 API 版本主题保留安装与选择记录，显示不兼容并进入内置界面。选择资源 `/console/theme-selection`、安装单项 GET 提供 ETag，选择与删除使用条件头。打包限制、GitHub 安装和恢复路径见 [主题](THEMES.md)。

`GET /events` 为管理员 SSE，同源浏览器直接使用 `new EventSource('/api/v2/events')`。非浏览器示例：

```bash
curl -N -b cookies.txt "$OPSD_API_URL/events"
```

SSE 是刷新通知，不保存命令结果；断线重连后重新 GET 对应资源。事件数据可能合并，不据此重放写入。`navigation` 事件只刷新所属节点的菜单偏好；编辑中的草稿保留原版本。

root 终端先以管理员会话 `POST /nodes/{node_id}/terminal` 创建票据，再使用返回的 `url`、同一 Cookie 和同源 Origin 建立 WebSocket。票据三十秒有效且单次使用。JSON 帧使用 `type: input|output|resize|exit`；`input`／`output` 的 `data` 为 Base64，每帧解码最多 32 KiB。`resize` 提供 `cols` 2～500、`rows` 2～300；Ctrl+C 发送 `{"type":"input","data":"Aw=="}`。发送 exit、断连或退出登录释放 root PTY 与其作业。原始终端输入输出不进入共享历史。

## S3 与集中监控

`GET /monitoring/history` 默认读取 24 小时，`range=7d` 或显式 UTC `from`、`to` 可查询最近七天的左闭右开窗口。`items` 保留集群时间桶，`group_by=node` 返回 `nodes`。`sample_count` 为桶内参与聚合的节点样本数，零表示缺口。`node_status` 给出各节点状态。部分读取失败返回 `200` 及 `unavailable`，全部目标读取失败返回 `503`。管理员可通过 `GET /nodes/{node_id}/monitoring/local` 读取本机历史库的目录、容量和采集状态。

“监控服务宿主”表示运行监控组件的节点；采集、归档、查询分别指样本生成、S3 保存和授权时序读取。`/monitoring/slos` 为 P4 计划的只读展示接口，当前尚未实现。目标与当前实现的区别见 [ADR 0001](adr/0001-monitoring-single-pipeline.md)。

| 接口 | 用途及写入条件 |
|---|---|
| `GET /storage/targets`、`GET /storage/targets/{id}` | 目标连接、公开 `ca_pem`、连接探测 `connection_check` 与归档检查 `check`。单项返回 ETag |
| `PUT /storage/targets/{id}` | 新建用 `If-None-Match: *`，更新用原 `If-Match`。`enabled=false` 停用。HTTPS 可提交至多 64 KiB 的公开 `ca_pem`。省略保留，空字符串恢复系统信任 |
| `POST /storage/targets/{id}/probe` | 使用 `Idempotency-Key` 和原 `If-Match`。正文可选 `prefix`。所属节点用 Store 凭据执行 `ListObjectsV2(MaxKeys=1)`，空结果为 `ready`，S3 请求失败返回 `200` 与 `failed`，所属节点不可达返回 `503` |
| `POST /storage/targets/{id}/check` | 使用 `Idempotency-Key`、原 `If-Match` 和正文 `prefix`。检查归档角色权限与生命周期，所属节点持久登记临时对象键，按原请求恢复 |
| `GET /monitoring/config`、`PUT /monitoring/config` | 配置 ETag 及条件写入，返回原持久 Operation |
| `GET /monitoring/status` | 授权节点的采集、缓冲、组件、归档及磁盘状态，可用 `node_id` 筛选 |
| `GET /monitoring/series` | 受控指标、资源与时间查询，按权限筛选后汇总 |

存储目标与监控配置要求管理员会话。S3 凭据按 Receive／Store／Compactor 分别提交，读取返回 `credential_ref` 和配置状态。探测与归档检查分别绑定目标版本及前缀。启用归档使用当期归档检查结果，正在使用的目标受引用保护。配置启用、停用和迁移通过原操作查询与显式重新处理入口恢复。

序列查询要求 `metric`，可选 `node_id`、`resource_id`、UTC `from/to`、`step_seconds` 及 `aggregate=sum|avg`。令牌需要对应的监控、容器或数据库读取权限，数据库实例范围来自已授权集群。默认最近 30 天、约 1200 点；每序列最多 10000 点，总计最多 250000 点，时间范围为最近 365 天。`step_seconds` 是返回点间隔，`source_resolution_seconds` 是允许使用的来源分辨率上限，0 表示原始数据；缩放到一秒后读取原始样本。缺口值为 `null`，S3 等部分读取故障通过 `partial`、`warnings` 和 `missing` 返回。

## 集群 S3 池

池操作使用管理员会话。写入和读取分别需要来源节点的 `write_storage`、`read_storage` 能力。

| 接口 | 请求与读回 |
|---|---|
| `POST /storage/pools/preview` | 提交 `name`、`nodes` 和可选 `port_offset`、`ec_enabled`。成员提交 `node_id`、`private_ip`、整数 `capacity_gib`，可选 `storage_root_id`、`failure_domain`。返回 `200`、30 分钟有效的 `plan_id` 以及选点、端口、实际文件系统和 A/B 分配 |
| `POST /storage/pools` | 使用 `Idempotency-Key`，正文含 `plan_id` 和 `credentials`（`access_key`、`secret_key`）。返回 `202 + Operation + Location`。同键查询原操作，异键复用已用计划返回 `409` |
| `GET /storage/pools` | 可选 `cursor`、`limit`，默认 50，最大 100。返回 `items`、`next_cursor` 和失联节点 `unavailable` |
| `GET /storage/pools/{id}` | 返回池状态、所属节点、公开 CA、各入口和成员健康，附强 `ETag`。支持 EC 的池另返回策略、校验片优先成员、反向转换状态和最近 100 个卷的转换记录 |
| `PUT /storage/pools/{id}/ec` | 提交 `enabled`，可选 `parity_preferred_node_ids`。`enabled=false` 时可加 `restore_replicas=true`。请求使用 `Idempotency-Key` 和池的 `If-Match`，返回 `202 + Operation + Location` |

预览至少需要三个独立故障域。普通成员总配额至少 7 GiB，Master／etcd 至少 12 GiB，所有成员的 B 数据卷至少 6 GiB。拓扑无效返回 `422`，端口冲突返回 `409`，挂载或端口已变化及计划过期返回 `412`，成员不可达返回 `503`。配额不足返回 `507`，详情提供成员、所需数据卷或文件系统可用量。建池失败按原操作查看步骤和请求回执，再通过现有重新处理入口恢复。S3 凭据由所属执行器使用，读取接口只返回公开 CA 和入口。

EC 默认关闭。启用需要至少四个独立故障域和建池时固定的衍生镜像。`ec_enabled` 控制新转换，`ec_restore_pending` 表示正在逐卷恢复跨域双副本。`ec_volumes` 返回布局、代际、卷健康、阶段、原执行标识和 `cleanup_pending`。`cleanup_pending=true` 表示新布局已持久提交，旧布局的清理尚待确认。只关闭 EC 时，已有 EC 卷继续读取。EC 设置冲突或池内有待执行的数据卷迁移时返回 `409`，无效拓扑或优先成员返回 `422`，当前可用容量不足返回 `507`。

反向转换按 SeaweedFS 普通卷空槽和可用字节选择两个独立故障域。预检容量不足返回 `507 insufficient_storage`。受理后确认容量不足时，原操作进入 `Failed` 并记录 `insufficient_storage`，池清除该次反向请求，原 EC 布局和分片继续提供读取。

## 节点存储根

`GET /nodes/{node_id}/storage-root` 返回节点的元数据目录、已登记数据根、实际组件绑定和当前申请，并附强 `ETag`。跨节点读取使用 `read_storage`，登记和迁移申请使用 `manage_storage_root`。HTTP 入口和相关回执要求管理员会话。

`PUT /nodes/{node_id}/storage-root` 使用 `Origin`、`X-CSRF-Token`、`Idempotency-Key` 和原 `If-Match`。两种正文如下。

```json
{"action":"register","mount_point":"/data1","relative_dir":"opsd"}
```

```json
{"action":"move","component":"database_data","component_id":"原部署 ID","target_root_id":"目标根 ID"}
```

`component` 支持 `archive`、`pool_data` 和 `database_data`。响应为 `202 + Operation + Location`。登记成功后读取 `roots`，迁移受理后读取 `pending.phase=pending_restart`，再到所属节点运行本机命令。路径或文件系统不符合要求返回 422，已存在迁移或绑定冲突返回 409，挂载不可用返回 503，容量不足返回 507。

`GET /monitoring/config` 返回归档当前生效的 `directory` 和可用的 `storage_root_id`。首次启用可指定登记根，省略时选择 `default`。已启用的归档使用 `archive` 迁移申请改变本机目录，直接提交不同目录或根返回 `409 relocation_required`。

## Prometheus 与 Grafana

指标保留根路径 `/metrics`，使用 Bearer，并按监控、容器及数据库读取授权过滤：

```yaml
scrape_configs:
  - job_name: opsd
    scrape_interval: 15s
    scheme: http
    metrics_path: /metrics
    static_configs:
      - targets: ['127.0.0.1:65533']
    authorization:
      type: Bearer
      credentials: '生成的令牌'
```

Accept 为 `application/openmetrics-text` 时返回 OpenMetrics，否则为 Prometheus 文本。Grafana 使用 Prometheus 数据源查询 `opsd_node_up` 及其他 `opsd_` 指标；Infinity 数据源可向 v2 JSON 地址附加 Bearer。原五分钟采集、七天历史继续服务；集中监控从启用时开始保存秒级数据，本地 30 天、S3 365 天。

具备本机监控读取权限的令牌可读取 `opsd_shared_sql_` 指标。阶段直方图区分获取连接、建连、SQL 和提交，获取连接阶段包含同步建连。建连指标也包括连接池后台建立的连接。请求计数、每秒到达量峰值和在途峰值用于回放负载。本机日志逐条记录超时阶段、待获取连接数、池占用和剩余时限。

## 原请求登记与恢复

入口配置 `stage2_request_recovery` 默认关闭。启用的入口经 `CREDENTIALS_DIRECTORY` 读取 `opsd-stage2-encryption` 和 `opsd-stage2-digest`，每个文件使用独立的 32 字节十六进制密钥。参与同一受理域的入口分别读取同一组逻辑密钥。共享 schema 继续使用版本 2。启用 2b 的操作只走支持登记的入口，旧版目标节点继续使用原有目标队列。

- 节点改名、节点配置修改和 `create_database` 在原写请求前调用 `POST /request-registrations`。使用原 `Idempotency-Key`，正文提交 `operation`、`target`、原 `body` 和原 `if_match`（如有）。返回 `enabled` 和写有效期。会话请求以 CSRF 校验，凭证由服务端保管。API Bearer 收到 `credential`，实际提交及备用读回须提供 `Idempotency-Credential`。
- 实际写请求地址和 `202 Operation` 响应沿用原契约。首次登记后写有效期为 24 小时。同一键、不同参数返回 `409 conflict`，同意图换键被拦截时返回 `409 duplicate_intent`，附可核对的原 ID。结果未知时继续查原请求，临时 404 仍保留待核对状态。
- 使用 `GET /requests/{request_key}?node_id=<原目标>&recovery=true` 读回，数据库变更的原目标是数据库集群 ID。过期后仍可按原主体与当前目标权限查询。Bearer 的跨入口读回要求令牌签发节点可达。浏览器管理员会话按节点独立归属，同一入口重登可恢复，按已知操作 ID 查询走原授权。
- `GET /request-registrations` 返回经认证主体的待核对项，不返回原凭证。确认已收到原操作的管理员会话可通过 `DELETE /request-registrations/{request_key}` 将该项移出待核对列表，原键回执和原操作仍可查询。
- 节点改名和配置变更的合法重复通过登记提交 `repeat_operation_id`、`reason` 和管理员会话的再次认证密码。确认绑定当前入口、会话、目标、参数和新键，60 秒内可消费一次。原操作须已成功，提交仍校验目标版本。

内部记录的来源分别为 `@opsd-2b-registration`、`@opsd-2b-intent` 和 `@opsd-2b-repeat`。外部请求来源由已认证成员公钥导出为 32 位十六进制值。dev.3 回执查询只匹配这个真实来源，迁移回退只查空来源，两个条件均不会命中内部记录。

内部登记暂无按龄删除。每次新登记增加一行，每个不同的已认领意图最多再增加一行，重试不会重复扩行。未消费的二次确认每个主体和意图最多保留一行，下次签发时替换。以每天 100 次新登记和 100 个不同意图估算，约 200 行、0.15–0.25 MiB／天，180 天约 3.6 万行、27–45 MiB。该估算包括内部索引余量，实际空间由键长度、密文、页填充和业务量决定。内部记录达到 10 万行或约 100 MiB 时复核容量，优先归档已核对且过期的登记，保留未决意图与原回执。

## v1 迁移

v1 路由已移除，返回 JSON 404。客户端同时升级路径、请求媒体类型、版本条件和结果处理：

| 原接口 | v2 |
|---|---|
| `/auth/login`、`/auth/session` | `/auth/sessions`、`/auth/sessions/current` |
| `/settings/version`、`/api-tokens/verify` | `GET /` |
| `/nodes/{id}/settings` | `/nodes/{node_id}/configuration` |
| `/nodes/{id}/firewall` | `/firewall/configuration` 与 `/firewall/status`；写入 `/changes`、`/actions` |
| `/databases/clusters` | `/database-clusters`；定义与 `/status` 分开 |
| 节点下容器／Compose | 增加 `/engines/{engine_id}/` |
| 任务保存、`/run`、`/runs` | PUT `/definition`、POST／GET `/executions` |
| 操作 `/confirm`、`/recover`、`/resolve`、`/cancel` | POST `/actions`，动作名进入正文 |
| 节点下 `/executions/{id}/logs` | `/operations/{id}/logs` |
| `/api-tokens` | `/nodes/{node_id}/api-tokens` |
| `/themes` 及安装、选择子路由 | `/console/theme-installations`、`/console/theme-selection` |
| PATCH `/settings/navigation` | PUT `/settings/navigation`，完整顺序及 `If-Match` |

从每个配置 GET 获取 ETag，资源写模型移除只读字段及正文 revision；actions／changes 保留模型要求的 `expected_revision`。错误读取 `detail`，列表遍历 `next_cursor`，未知结果通过原请求键查询。HTTP 类型与持久领域类型分开，升级不重写历史操作 JSON，不回放旧请求。

节点能力 `api_authorization_version: 2` 声明新增身份及授权语义；目标缺少能力时拒绝对应写入。升级保留原身份、配置、账号、令牌权限、任务、操作、请求键与恢复记录。接口生成、授权定义、内置控制台和 React／Vue 主题验证使用同一 OpenAPI。
