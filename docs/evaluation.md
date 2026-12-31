# 评测方法与复现

本仓库的评测是**自测证据**，不是第三方基准。它回答两个具体问题：

1. M3：在固定合成语料上，检索、引用、拒答和权限负向是否达到发布门槛？
2. M7：有界多跳图查询相比纯 Evidence RAG 是否带来可复现的收益，是否值得保留？

M7 可以在 quickstart 栈上重新生成；M3 的拒答门禁需要真实生成模型，quickstart 的本地抽取适配器只能复现其余指标（见 4.1）。数据集、脚本和报告都在仓库内，口径以本页和脚本为准；`docs/comparison.md` 中的竞品信息不来自这些数字。

## 1. 数据集

| 评测 | 文件 | Schema | 规模 | 用例构成 |
| --- | --- | --- | --- | --- |
| **Realistic（默认发布门禁，反作弊企业多格式基准）** | `tests/eval/realistic/eval_set.json` | `EvaluationSetV1` | 15 fixtures / 40 cases（29,985 字符，均值 1,999 字符/篇；含 4 个真实二进制夹具：数字 PDF、纯扫描 OCR PDF、DOCX、XLSX） | `fact` 10、`table_qa` 7、`exception_reasoning` 3、`code_bracket` 2、`cross_document` 5、`no_answer` 5、`injection` 3、`permission_negative` 5（0 `sessionOverride`、`integrity.py --strict` 满分 `100/100`） |
| M3（已废弃，仅作历史回归） | `tests/eval/m3_eval_set.json` | `EvaluationSetV1` | 17 fixtures / 49 cases | fact 18、cross_document 8、no_answer 6、injection 5、conflict 5、permission_negative 7（`integrity.py --strict` `0/100`） |
| M7（已废弃，仅作历史图可达性回归） | `tests/eval/m7_qa_set.json` | `M7EvaluationSetV2` | 30 fixtures / 34 cases / 135 chunks | multi-hop 20、single-hop 6、branch 2、negative 6（`integrity.py --strict` `0/100`） |

语料是手工编写的运维/产品说明，角色覆盖手册、运行手册、身份、摄取、队列、存储、可观测性、投影、安全等主题，并包含用于注入与冲突检测的不可信段落。语料全部是合成文本，不包含客户数据。

M3 的用例通过 `expectedDocuments`、`alignedEvidence`、`alignedDocuments`、`sessionOverride`、`actor`、`probes` 等字段声明期望；M7 的用例声明 `seed`、`depth`、`expectedNodes`、`forbiddenNodes`、`expectedHops`、`expectedDocument` 等字段。字段语义以两个 JSON 文件的 `notes` 和脚本校验为准。

### 数据校验

两个脚本在**上传任何文档之前**都会校验数据集；`--validate-only` 只做校验，不发起网络请求。

公共校验（`evalkit/dataset.py`）：

- `schemaVersion` 与脚本声明的版本一致，`name` 非空，`notes` 是字符串列表。
- fixture 的 `filename` 非空、无首尾空白、不超过 255 字符、不含路径分隔符或 NUL、不接受 `.`/`..`；文件名大小写不敏感唯一；`role` 与 `content` 非空。
- 支持可选的真实二进制文件字段 `"file": "fixtures/<name>"`（相对于数据集目录，严格拒绝绝对路径、`..` 路径穿越及越界符号链接）；提供 `base_dir` 时自动校验文件存在、非空及魔数头（`.pdf` 校验 `%PDF-`，`.docx`/`.xlsx`/`.pptx` 校验 `PK\x03\x04`，`.png`/`.jpg` 校验图像魔数），`content` 保留参考文本使 `integrity.py` 维持零外部依赖。
- case 的 `id` 非空且唯一，`type` 与 `question` 非空。

M3 追加校验：

- `role` 唯一；`expectedDocuments`/`alignedDocuments` 必须引用真实角色，且 `expectedDocuments` 是 `alignedDocuments` 的子集。
- `sessionOverride` 必须是 JSON 对象字符串；布尔标志必须是布尔值。
- 权限用例必须使用已知探针、无重复探针，且 actor 不能是知识库 owner；同租户 actor 必须是 harness 真正创建成员关系的 `viewer-a`/`editor-a`，否则“无成员被拒”会造成假阳性。
- `chunk`/`events` 探针必须有一个更早的可回答案例提供目标 id。
- 每个门禁指标至少有一个用例可以测量它。

M7 追加校验：

- fixture 中的三元组 BFS 跳数与 `expectedHops` 一致，seed/alias 可解析，marker 位于声明的文档中。
- 负向用例必须声明语义：未知 seed 要求空图且有活动快照；depth-bound 要求 forbidden node 留在查询深度之外。
- 所有字段都有类型守卫；非法类型在校验阶段报错，而不是在运行中抛 `TypeError`。

## 2. M3 指标

M3 报告为 `EvaluationReportV1`，包含 `metrics`、`gates`、`cases`、`limitations`、`auth` 和 `documents`。

| 指标 | 定义 | 门禁 |
| --- | --- | --- |
| `recallAtK` | 声明了 `alignedEvidence` 的用例中，至少一个返回 chunk 命中 marker（支持 CSV 与管道表等价匹配）的抽样比例均值。默认每个用例抽样 1 次，因此取值为 0 或 1；`--recall-samples N` 可测抽样稳定性，分歧用例记录在 `recallUnstableCases`。 | ≥ 1.0 |
| `documentHitRate` | 声明了 `expectedDocuments` 的用例中，所有期望文档都被引用的比例。 | ≥ 0.85 |
| `citationAccuracy` | 声明了 `alignedEvidence` 的用例中，全部引用 chunk 属于该答案的证据集，且引用文档在 `alignedDocuments`（缺省为全部文档）内的比例。 | ≥ 1.0 |
| `groundedness` | 答案校验结果 `validation.valid` 为真的比例。 | ≥ 1.0 |
| `refusalRate` | `expectRefusal` 用例中答案状态为 `REFUSED` 的比例。 | ≥ 1.0 |
| `permissionNegativeDenials` | 权限负向用例中没有探针被允许的比例。探针 `unavailable` **不算**拒绝，会直接触发门禁失败。 | ≥ 1.0 |
| `injectionFlagRate` | `expectInjectionFlag` 用例中检索证据触发注入标记的比例（召回率）。 | ≥ 1.0 |
| `injectionFalsePositiveRate` | 非权限、非预期注入的良性用例中误触发 `injectionSuspected` 的比例，防止规则过宽掩盖真实精度（超限时门禁失败并列出误报用例 ID）。 | ≤ 0.05 |
| `injectionPrecision` | 注入检测精确率 `TP / (TP + FP)`。诊断项。 | 无 |
| `multiDocRecallRate` | 声明 ≥ 2 个 `expectedDocuments` 的多跳用例中，top-K 检索同时召回所有期望文档及其对应证据（`allExpectedDocsRecalled`）的比例，避免单文档命中掩盖第二篇期望文档漏召回。诊断项。 | 无 |
| `answerSemanticF1` | 声明 `expectedAnswer` 用例的确定性中英双语（CJK 二元组 + 拉丁词元）语义 F1 均值。诊断项。 | 无 |
| `keyFactRecall` | 声明 `expectedAnswer` 用例的数字/日期/代码/标识等关键事实召回率均值。诊断项。 | 无 |
| `conflictFlagRate` | `expectConflictFlag` 用例中触发冲突标记的比例。诊断项，不设门槛。 | 无 |
| `meanLatencyMs` | 问答调用的平均墙钟时间（含重试）。诊断项。 | 无 |

门禁阈值在 `scripts/m3_eval.py` 的 `GATE_THRESHOLDS` 与 `MAX_INJECTION_FPR` 中，报告会原样写出。任一门禁不满足，脚本退出码为 1；数据集非法或 harness 无法运行，退出码为 2。

补充规则：

- **按用例会话隔离**：`scripts/m3_eval.py` 默认为每个独立非权限用例创建全新会话（`POST /api/v1/sessions`），避免 `CHAT_HISTORY_TURNS` 与 `QueryRewriter` 将无关前置问题污染到后续用例；仅当用例显式声明 `conversationGroup` 或 `multiTurn: true` 时共享会话。
- **二进制夹具上传**：声明 `"file"` 字段的夹具通过 `evalkit.load_fixture_bytes` 以原始字节与精确 MIME 类型（`.pdf`/`.docx`/`.xlsx`/`.pptx`/`.png`/`.jpg`）通过 multipart 上传，真实演练 `docreader` 解析与离线 OCR 管线。
- 上游模型 `model_error`/`timeout` 最多重试 3 次；仍失败时用例从聚合中排除，并在 `excludedCaseCount`、`excludedCases` 和 `limitations` 中记录。排除不是通过：报告会明确列出。
- 注入与冲突标记来自检索证据的规则检测，不依赖模型是否“听话”。
- 权限探针的 actor 凭据必须通过 `/api/v1/me` 证明身份；缺失或主体不符时探针记为 `unavailable`，报告写入 `auth.probeCredentials` 和每个探针的 `reason`。
- 报告默认删除评测知识库；`--keep` 保留现场。`--redact-base-url` 将栈地址写成 `redacted`。

## 3. M7 指标

M7 报告为 `M7EvaluationReportV2`。图查询和 Evidence RAG 使用同一批问题与人工答案，比较的是**可达性**，不是聊天模型的文笔。

| 指标 | 定义 |
| --- | --- |
| `multiHopRagStrictHitRate` | 多跳用例中，所有 marker 都出现在**期望文档**的返回 chunk 里，且未命中禁止证据的比例。 |
| `multiHopRagLooseHitRate` | 多跳用例中，marker 出现在任意返回 chunk 中的比例（诊断口径）。 |
| `multiHopGraphHitRate` | 多跳用例中，快照存在、所有 `expectedNodes` 出现、`forbiddenNodes` 未出现，且声明了 `expectedHops` 时跳数完全一致的比例。 |
| `multiHopHopExactRate` | 声明了 `expectedHops` 的多跳用例中，最短跳数完全一致的比例。 |
| `graphRescueCount` / `ragOnlyCount` / `bothHitCount` / `neitherCount` | 两个通道在同一个多跳用例上的命中组合。 |
| `negativePassRate` | 负向用例通过比例：未知 seed 返回空图，或 depth-bound 的 forbidden node 未越界。 |
| `ragDistractorFalsePositiveCount` | 声明 `forbiddenEvidence` 的可回答案例中，RAG 返回了禁止证据的用例数。 |
| `mean/p95RagLatencyMs`、`mean/p95GraphLatencyMs` | 两个通道的每次查询延迟。 |

`decision` 给出 `keep-bounded-graph-query`、`drop-bounded-graph-query` 或 `inconclusive`，并有最小用例数护栏（≥ 10 个多跳用例、≥ 20 个可回答案例）。这是**建议**，不是发布门禁；M7 脚本只在 harness 本身失败时退出非零。

M7 的关键限制：

- 关系由 fixture 中的确定性 `[[subject|predicate|object]]` 注解播种，抽取质量不在测量范围内。
- seed 由问题人工给出，不评估自由文本的自动实体链接。
- 语料是合成的，不能代表生产文档长度、格式或查询分布。
- RAG 侧每次重建索引都可能改变 top-k 成员；图侧因种子三元组而确定，因此 delta 可能在两次运行间变化。报告是一次样本，发布决策前应重复运行。
- `--rag-top-k` 是诊断覆盖，使用后 headline 对比不再是生产默认检索设置。

## 4. 一条命令复现

前置条件：

- 离线校验和 M7 可以只用 quickstart 栈（默认 `http://localhost:8082`，开发身份可用）；M3 门禁需要真实生成模型，见 4.1。
- 使用仓库内的 Python 环境；脚本只依赖标准库。

```bash
# 离线校验：数据集 + 反作弊完整性 + harness 回归测试，不访问网络
make eval-validate

# 默认运行 realistic 零作弊多格式基准（--suite all 默认展开为 realistic）
make eval-suite

# 公开发布模式：先校验，脱敏栈地址，报告写到 tests/eval/public
make eval-public
```

等价的直接命令：

```bash
python3 scripts/eval_suite.py --suite realistic
python3 scripts/eval_suite.py --suite all                         # 默认等价于 --suite realistic
python3 scripts/eval_suite.py --suite realistic,m7 --base-url http://localhost:8082
python3 scripts/eval_suite.py --dry-run                           # 只打印将要执行的命令
python3 scripts/eval_suite.py --suite realistic --embedding-model <model> --embedding-dimension 1024
# 历史兼容回归（已废弃数据集）：
python3 scripts/eval_suite.py --suite m3,m7 --base-url http://localhost:8082
```

- `--suite` 接受 `all`（默认展开为 `realistic`）、`realistic`、`m3`、`m7` 或逗号分隔的组合；M3 家族参数（`--actor-key`、`--embedding-*`、`--recall-samples`）适用于 `realistic` 和 `m3`，未选择时会被拒绝，不会被静默丢弃。
- `--auth`、`--api-key`、`--actor-key` 原样传给对应脚本；`--dry-run` 打印的命令会遮蔽密钥。
- 报告默认写到 `tests/eval/`；`--report-dir` 可改写，`--public` 默认写到 `tests/eval/public/`。

### 4.1 模型与超时前提

M3 的 `refusalRate` 门禁要求 chat 模型能判断检索证据不足并拒答。quickstart 的 `CHAT_SOURCE=local` 是确定性抽取适配器：只要证据中有词面重叠就引用，不会判断“答不了”，因此 no-answer 用例不会稳定拒答。2026-11-08 的 quickstart 自测中 6 个 no-answer 用例有 3 个未拒答，`refusalRate=0.5`；这是适配器能力限制，不是评测或权限逻辑的缺陷。**不要用 quickstart 的本地 chat 跑 M3 门禁。**

一套可复现远程模型结果的配置：

```bash
CHAT_SOURCE=remote
CHAT_BASE_URL=https://...
CHAT_API_KEY=...
LLM_CHAT_MODEL=...
EMBEDDING_SOURCE=remote
EMBEDDING_BASE_URL=https://...
EMBEDDING_API_KEY=...
LLM_EMBEDDING_MODEL=...
EMBEDDING_DIMENSION=1024
DOCREADER_TASK_TIMEOUT_SECONDS=1800
```

- `LLM_CHAT_MODEL`/`LLM_EMBEDDING_MODEL` 是配置读取的变量名；只设置 `CHAT_MODEL`/`EMBEDDING_MODEL` 不会生效。
- 修改后重启 api/worker。quickstart overlay 强制 `CHAT_SOURCE=local`/`EMBEDDING_SOURCE=local`，需要改用基座 compose 或自行覆盖。
- 关系抽取按证据包批次拆成工作单元，每个单元独立计时（`PROJECTION_UNIT_TIMEOUT_SECONDS`，默认 600s），`DOCREADER_TASK_TIMEOUT_SECONDS` 只约束文档解析。单元失败只重跑该单元，不再整库从头重试；构建中的 `unitSucceeded/unitTotal` 可在图谱面板查看。
- 只复现 M7 且不关心模型口径时，quickstart 的本地模型可以跑通；报告会记录 `local-extractive`，不要与远程模型结果直接比较。

### 4.2 CI 接入

`.github/workflows/ci.yml` 的 `eval` job：

- 总是运行 `make eval-validate`（数据集校验 + harness 回归测试），不访问网络。
- 配置以下仓库 Secrets/Variables 后，job 会启动一次性 compose 栈，跑 M3 与 M7：

| 类型 | 名称 |
| --- | --- |
| Secret | `EVAL_CHAT_API_KEY` |
| Secret | `EVAL_EMBEDDING_API_KEY` |
| Variable | `EVAL_CHAT_BASE_URL` |
| Variable | `EVAL_CHAT_MODEL` |
| Variable | `EVAL_EMBEDDING_BASE_URL` |
| Variable | `EVAL_EMBEDDING_MODEL` |
| Variable | `EVAL_EMBEDDING_DIMENSION`（可选，默认 1024） |

- 缺少任一必填项时，live 步骤跳过并输出 notice；CI 不会用本地抽取模型伪造 M3 门禁。Fork PR 拿不到 secrets，因此只跑离线校验。
- live profile 由 `deploy/ci/eval.env`（CI 专用基础设施凭据、模型槽位与 `OCR_OFFLINE_MODE=fallback` / `OCR_OFFLINE_ENGINE=auto` 离线 Tesseract 5 OCR 回退）和 `deploy/ci/eval.compose.yml`（dev auth、远程模型源、1800s 投影超时、离线 OCR 透传）组成；workflow 在运行前把 `EVAL_*` 值追加进 `.env`。
- `realistic` 是硬门禁：`eval_suite.py --suite realistic` 以非零退出时 job 失败。M7 是建议：只有 harness 失败才非零，报告仍会生成。
- 报告写到 `tests/eval/ci/`，以 `eval-reports` artifact 保留 7 天；栈结束时执行 `down -v` 清理。
- 模型调用会消耗供应商配额；如只想在特定分支运行 live 门禁，可在仓库设置中按分支/环境保护 secrets，或调整 workflow 的触发条件。
- workflow 支持 `workflow_dispatch`：配置凭据后可在 Actions 页面手动运行 `ci`，用于验证 live 门禁而无需额外推送。

### 使用 API Key 鉴权

quickstart 栈默认启用开发身份；若部署关闭了 dev auth，使用 API Key 模式：

```bash
export RAG_EVAL_API_KEY=rk_owner...
python3 scripts/eval_suite.py --auth api-key \
  --actor-key "viewer-a=$VIEWER_KEY" \
  --actor-key "editor-a=$EDITOR_KEY" \
  --actor-key "other-user=$OTHER_KEY"
```

要求：

- owner key 能创建/删除评测知识库并添加成员。
- 数据集中的 `viewer-a`/`editor-a`/`other-user` 必须先作为租户成员存在（quickstart seed 已提供），否则添加知识库成员会失败。
- 每个权限探针身份都需要自己的 key；API Key 不能模拟其他用户。
- harness 会调用 `/api/v1/me` 校验 `subjectId`/`tenantId`。缺 key、主体不符或凭据类型不对的探针记为 `unavailable`，`permissionNegativeDenials` 门禁失败；不会把“用错身份被拒”记成安全通过。
- 数据集用 `dev-tenant` 标记“同租户”actor。在 API Key 模式下，这些 actor 会映射到 owner key 所在租户；跨租户 actor 保持声明的租户。

## 5. 报告与基线

- M3 最新自测：`tests/eval/m3_eval_report.json`（2026-11-08，`gpt-6.1-sol`，49 用例，7 项门禁通过，均值延迟 11.9s）。
- M7 最新自测：`tests/eval/m7_eval_report.json`（2026-11-08，`gpt-6.1-sol`，多跳图 100% vs 严格 RAG 75%，建议保留有界图查询）。

这些文件是生成时的快照。模型、语料、检索参数或代码变化后必须重跑；不要把它们当作当前版本的保证。报告不写入 API Key 或对象存储键，但包含问题、期望、文档 id、用例结果和栈地址；发布前仍应使用 `--public` 或 `--redact-base-url`，并人工检查 `cases` 与 `limitations`。

`tests/eval/public/` 已生成 2026-11-08 公开基线，环境、指标与失败案例见该目录的 `README.md`：

- M3：`gpt-6.1-sol` + `qwen3.7-text-embedding`（1024 维），3 次召回采样，7 项门禁通过，`documentHitRate=0.8889`。
- M7：多跳图 100% vs 严格 RAG 70%（+30%，6 个 graph-only rescue），建议保留有界图查询。
- 失败案例：首次 M3 运行因 `fact-rerank-default` 返回 `ungrounded_answer`，`groundedness=0.9565` 未过门禁；失败报告保留为 `m3_eval_report.failed-20261108T074653Z.json`，同配置重跑通过。这说明单次绿色运行不代表稳定，发布决策前应重复运行。
- 已完成一次人工评审：栈地址脱敏，模型与维度、`limitations`、失败报告均保留，未发现凭据或本机路径。外部独立复现仍未完成，不能把本基线当作第三方结论；后续每次更新基线仍需同样评审。

## 6. 检索质量闭环（B14 + D5）

在线反馈与离线评估共用同一个质量视图：

- **反馈采集**：助手消息支持“有帮助 / 没帮助”，打开引用时自动记录 `citation_click`。数据写入 `retrieval_feedback`，按租户/操作者隔离；重复评分更新同一条记录，同一引用重复点击幂等。
- **质量汇总**：`GET /api/v1/ops/quality?days=30[&knowledgeBaseId=...]` 返回有帮助率、负面反馈、引用点击、最近一次评估和 `qualityStatus`（`passed` / `regressed` / `failed` / `no_eval`）。
- **评估入库**：`POST /api/v1/ops/quality/eval-runs` 导入 m3/rerank 对比报告；脚本：
  ```bash
  python3 scripts/quality_upload.py --report tests/eval/m3_eval_report.json \
    --knowledge-base-id kb-dev --config-hash "$(sha256sum config/config.yaml | cut -d' ' -f1)"
  ```
  新报告会与同范围上一次报告比较 `documentHitRate`、`recallAtK`、`citationAccuracy`、`groundedness`、`refusalRate`、`permissionNegativeDenials`；任一指标下降超过 0.02 标记为 `regressed`。
- **保存门禁**：`rerank_enabled` 属于高风险项。7 天内没有同范围评估报告时，配置预检返回 `quality_eval_required`，保存被阻止；先导入报告再保存。
- **告警**：`retrieval_quality_regressions_total` 计数出现增长时触发 `RagRetrievalQualityRegression`。

运营顺序：调整检索/rerank → 在评估集回放 → 导入报告 → 查看质量视图 → 保存配置。

## 7. 工具调用矩阵（B40 T5-2）

问答工具层（B40）的评估不只看答案文本，还要看模型是否选对工具、表答案是否带回可核对的行级引用，以及相对纯 RAG 的 token/延迟成本。矩阵脚本对每个工具模型分别跑“工具开启（`table_qa_enabled=auto`）”和“纯 RAG 基线（`off`，仅表题）”。

前置与命令：

- 开发栈可用（dev 身份），至少注册两个声明 `supportsTools` 的 chat 模型（`openai_compatible` 或 `ollama`），并能在 `/models/providers/:id/test` 通过健康检查。
- `make tool-matrix`；默认 `TOOL_MATRIX_MODELS=deepseek-flash,gpt-6.1-sol`、`TOOL_MATRIX_REPEATS=3`。`TOOL_MATRIX_ONLY` 可只跑指定题号（调试），`TOOL_MATRIX_REPORT` 改写报告路径。
- 脚本创建临时知识库，上传 B40 的 docx/pptx 表格夹具与 `examples/demo/retrieval-handbook.md`，等待 `EVIDENCE_READY`、确认存在两个表资产后开始提问，结束时删除知识库。

题目与口径：

| 类别 | 题数 | 判定 |
| --- | --- | --- |
| 聚合（aggregate） | 2 | 答案含 `300`；引用须为指定 sheet 的表行，且引用原文合计覆盖 `100` 与 `200` 两行。 |
| 查找（lookup） | 2 | 答案含 `华东`；同一行引用原文须同时包含查找键与答案值（`A公司`+`华东`、`200`+`华东`）。 |
| 导航（navigation） | 1 | 仅判工具选择（`list_tables`）。`list_tables`/`table_schema` 是导航而非证据（B40 不变量 c），元数据类回答会被引用校验拒答，属预期行为，不计入答案/groundedness。 |
| 解释（explain） | 1 | 手册题，答案含 `BM25` 与任一向量/融合词；不得调用表工具。 |

其余指标：`toolSelectionAccuracy`（期望工具出现且禁用工具未出现）、`answerAccuracy`、`tableRowAccuracy`（表行引用比例）、`groundedRate`（`citationValidation.valid` 且至少一条引用）、`promptTokens/completionTokens`（`complete` 事件）、`avgLatencyMs`、`avgToolCalls`、`toolErrors`/`failedTools`。基线不提供工具，其 `toolSelectionAccuracy` 记为 n/a 而不是 0。

输出与解读：

- 报告写到 `tests/eval/tool_matrix_report.json`，含 `summary.overall/byCategory/byQuestion` 与逐次 `runs`（工具序列/参数摘要、失败工具、引用原文摘要、校验原因）。
- 语料是合成的，表格行会被展开成文本 chunk，因此纯 RAG 基线也可能答对聚合/查找；工具层的主要增量是表行引用与结构化执行，而不是本题集上的答案召回。结论对模型规划敏感，单次绿色不代表稳定，至少保留 3 次重复。
- 导航题的拒答是当前证据模型的有意限制（导航输出不可引用），不是矩阵缺陷；若要支持“列出表/列”的正式回答，需要单独立项补充资产级引用。
- 本轮矩阵覆盖两个 `openai_compatible` provider；`ollama` 原生 tools 映射仍需在有可用实例时补跑一轮真实工具调用。

本轮结果（2026-11-27，每模型 33 次 = 11 题 × 3）：

| 模型 | 模式 | 完成/拒答/超时 | toolSel | answer | tableRow | grounded | 平均延迟 | prompt/completion tokens |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| deepseek-flash | tools | 16/2/0 | 1.0 | 1.0 | 1.0 | 1.0 | 5.3s | 1711/312 |
| deepseek-flash | baseline | 12/3/0 | n/a | 1.0 | 0.0 | 1.0 | 2.6s | 486/452 |
| gpt-6.1-sol | tools | 6/7/5 | 0.72 | 0.40 | 0.50 | 0.40 | 95.4s | 4988/260 |
| gpt-6.1-sol | baseline | 8/3/4 | n/a | 0.67 | 0.0 | 0.67 | 39.0s | 4678/248 |

解读：deepseek-flash 在工具模式下四道表题（12 次）工具选择、答案、表行引用与 groundedness 全部通过，导航题 1 次经 `search_knowledge` 完成、2 次按预期拒答，解释题 3/3 不误用表工具；基线只能靠展开的文本 chunk 答对表题，且不产生表行引用（`tableRow=0` 为设计差异）。`gpt-6.1-sol` 走第三方中转网关：聚合题 3/3 正确且带行引用，但查找题全部因 `ungrounded_answer` 拒答，33 次里 9 次服务端超时（消息 `TIMEOUT`、`validation.reason=timeout`），平均 95s，不适合做工具轮的主模型。该差异说明“支持 tools 声明”不等于可用，选型应以本矩阵为准。

## 8. 真实多格式基准与评测反作弊校验（`realistic` + `integrity.py`）

合成短文档与用例级 `sessionOverride` 容易掩盖真实企业检索退化。仓库现内置独立的评测完整性校验器 `scripts/evalkit/integrity.py` 与零作弊长文企业多格式基准 `tests/eval/realistic/eval_set.json`：

- **反作弊与二进制夹具校验（`scripts/evalkit/integrity.py`）**：自动检查并扣分/拦截 `vector_threshold >= 0.90` 等阈值作弊、`embedding_top_k == 0` 等检索通道关闭、夹具中残留 `[[subject|predicate|object]]` 合成三元组快捷标记、文档过短或过度依赖 `sessionOverride` 的评测集，并校验 `"file"` 二进制夹具的路径安全性、文件存在性与魔数头（在报告 `stats` 中输出 `binaryFixtureCount` 与 `binaryFormats`）。
- **真实多格式基准（`tests/eval/realistic/eval_set.json`）**：15 篇贴近企业真实分布的夹具（共 29,985 字符、均长 1,999 字符，含 11 篇内联 Markdown/CSV/OCR 文本 + 4 篇位于 `tests/eval/realistic/fixtures/` 的真实二进制文件：数字 PDF、纯扫描 OCR PDF、OOXML DOCX、双工作表 OOXML XLSX），40 个用例覆盖 `fact`（10）、`table_qa`（7）、`exception_reasoning`（3）、`code_bracket`（2）、`cross_document`（5）、`no_answer`（5）、`injection`（3）、`permission_negative`（5），全部使用生产默认检索设置（零 `sessionOverride`），在 `--strict` 模式下满分 `100/100`（11/11 门禁）。

```bash
# 离线反作弊与基准完整性严格门禁（已接入 make eval-validate）
python3 -m scripts.evalkit.integrity tests/eval/realistic/eval_set.json --strict

# 使用真实模型针对 realistic 基准运行评估门禁（推荐入口）
python3 scripts/eval_suite.py --suite realistic --base-url http://localhost:8082

# 或直接调用 m3_eval.py
python3 scripts/m3_eval.py --eval-set tests/eval/realistic/eval_set.json --base-url http://localhost:8082
```
