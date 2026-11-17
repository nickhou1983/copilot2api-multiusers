# 原生 `/v1/responses` 流式透传：`item_id` 稳定化实现文档

> 状态：**已实现并部署**
> 分支：`research/item-id`
> 范围：`proxy/stream.go` 中 `streamResponse` 的 `/responses` 分支（新增 `responsesItemIDStabilizer` 归一化器）及 `proxy/stream_test.go` 单元测试
> 不涉及：`/v1/chat/completions` 流式路径、`proxy/responses_translate.go`（Responses → Chat Completions 转换）、`anthropic/responses_bridge.go`（Responses → Anthropic Messages 转换）

---

## 1. 背景与问题现象

### 1.1 客户端报错现象

当使用严格遵循 OpenAI Responses API 规范的客户端（如 **OpenCode TUI** / Vercel AI SDK `@ai-sdk/openai`、**Codex CLI** 等）通过 `copilot2api` 调用仅支持 `/responses` 端点的模型（例如 `gpt-6.1-sol`、`gpt-5.4`、`gpt-5.3-codex` 等）时，流式输出会立即中断并抛出如下错误：

```text
text part in5L2AUdsf/F2be5U2efjBdeWHeef227JcVD7335L53b4A6H7c... not found
```

其中 `in5L2AUdsf/...` 是一段长约 430 字符的加密 Base64 字符串。

### 1.2 根因：GitHub Copilot 上游轮换 `item_id`

在官方 **OpenAI Responses API** 的 SSE 协议契约中，同一个输出项（由 `output_index` 标识）在其完整生命周期内必须保持恒定的 `item.id` / `item_id`：

1. `response.output_item.added`：创建输出项，携带 `output_index: 0` 与 `item.id = "<ID_A>"`
2. `response.content_part.added`：携带 `output_index: 0` 与 `item_id = "<ID_A>"`
3. `response.output_text.delta`：携带 `output_index: 0` 与 `item_id = "<ID_A>"`
4. `response.output_text.done` / `response.content_part.done`：携带 `output_index: 0` 与 `item_id = "<ID_A>"`
5. `response.output_item.done`：携带 `output_index: 0` 与 `item.id = "<ID_A>"`
6. `response.completed`：最终快照 `response.output[0].id = "<ID_A>"`

客户端 SDK（如 `@ai-sdk/openai` 的 Responses 流解析器）在收到 `response.output_item.added`（或 `content_part.added`）时，以当时的 `item.id` 为键注册活跃文本块：`activeTextParts[item.id] = part`。当后续 `response.output_text.delta` 到达时，SDK 执行 `activeTextParts[event.item_id]` 查找目标块；若未命中，直接抛出：

```ts
throw new Error(`text part ${event.item_id} not found`);
```

然而，**GitHub Copilot 的 `/responses` 上游并非返回固定短 ID（如 `msg_xxx`），而是将每个 SSE 事件的内部状态签名编码为 ~430 字符的 Base64 令牌放入 `item.id` / `item_id`，并在每次事件发射时轮换该值**：

```text
event: response.output_item.added
data: {"type":"response.output_item.added","output_index":0,"item":{"id":"<Base64_Token_1>","type":"message",...}}

event: response.output_text.delta
data: {"type":"response.output_text.delta","output_index":0,"item_id":"in5L2AUdsf/...<Base64_Token_2>","delta":"Hello"}
```

由于 `<Base64_Token_2> != <Base64_Token_1>`，下游 SDK 字典查找必然失败。

### 1.3 社区同类报告印证

| 社区 Issue / PR | 状态 | 核心结论与修复方式 |
| --- | --- | --- |
| [anomalyco/opencode#2758](https://github.com/anomalyco/opencode/issues/2758) | Closed | 首次定位 Copilot `/responses` 返回加密 Base64 `item_id` 且每次事件轮换，导致 `@ai-sdk/openai` 报 `text part ... not found` |
| [anomalyco/opencode#4914](https://github.com/anomalyco/opencode/issues/4914) / [#9124](https://github.com/anomalyco/opencode/issues/9124) / [#45013](https://github.com/anomalyco/opencode/issues/45013) | Closed / Open | OpenCode 在直连 Copilot Provider 时改用 `output_index` 追踪流块，但把 `copilot2api` 配置为标准 OpenAI 兼容端点时仍走标准 `@ai-sdk/openai` 校验 |
| [coder/xum#2967](https://github.com/coder/xum/issues/2967) | Closed | 明确指出需在流处理层按 `output_index` 建立 `item_id` 映射以屏蔽 Copilot 上游轮换 |
| [atus/hermes-agent#4](https://github.com/atus/hermes-agent/pull/4) | Merged | 按 `output_index` 将后续事件的 `item_id` 改写为首次出现的 `item.id` |
| [farion1231/cc-switch#7977](https://github.com/farion1231/cc-switch/issues/7977) / [#8025](https://github.com/farion1231/cc-switch/pull/8025) | Merged | 同类网关代理在流转发层实现 `output_index -> 首次真实 item.id` 锁定，同时保留原生加密 ID 以兼容多轮回传 |

---

## 2. 代理内部路径排查

在 `copilot2api` 中，共有三条路径消费上游 `/responses` SSE 流，受影响情况如下：

| 路径 | 源码位置 | 是否受 `item_id` 轮换影响 | 原因 |
| --- | --- | --- | --- |
| **1. 原生 `/v1/responses` 流式透传** | `proxy/handler.go:handleResponses` → `proxy/stream.go:streamResponse` | **是（本次修复目标）** | 原实现按行原样转发上游 SSE，未做任何 `item_id` 归一化 |
| **2. Chat Completions → Responses 转换** | `proxy/responses_translate.go:streamResponsesToChatCompletions` | 否 | 仅提取 `delta`、`call_id` 等字段组装 `chat.completion.chunk`，不向下游暴露 `item_id` |
| **3. Anthropic `/v1/messages` → Responses 转换** | `anthropic/responses_bridge.go:convertResponsesStreamToAnthropic` | 否 | 按事件类型与自身 `blockIndex` 转换，不校验 `item_id` 前后一致性 |

因此，问题严格收敛在 `proxy/stream.go` 的 `streamResponse`（当 `endpoint == "/responses"` 时）。

---

## 3. 架构设计与约束

### 3.1 核心策略：按 `output_index` 锁定首次上游真实 ID

在单次 `/responses` SSE 流生命周期内，维护映射表 `byOutputIndex map[int]string`：

- 当某个 `output_index` **首次**出现非空 `item.id`（通常在 `response.output_item.added`）或 `item_id` 时，将该上游真实 ID 记录为 `byOutputIndex[output_index]`。
- 后续所有携带相同 `output_index` 的事件（`content_part.*`、`output_text.*`、`reasoning_*`、`function_call_arguments.*`、`output_item.done` 等），若其 `item.id` 或 `item_id` 与首次记录值不同，则原地改写为 `byOutputIndex[output_index]`。
- 在终结事件（如 `response.completed` / `response.incomplete`）的 `response.output` 数组中，按下标 `i`（对应 `output_index`）将 `response.output[i].id` 同步改写为 `byOutputIndex[i]`。

### 3.2 为什么必须保留上游首次真实 ID（而非生成合成短 ID `msg_0`）

部分简易脚本会将 `item.id` 强行替换为合成短 ID（如 `msg_0`、`fc_1`）。这种做法在单轮对话中看似可行，但在**多轮对话或工具调用回传**时会引发严重故障：

- 客户端在下一轮请求中，往往会将上一轮 `response.completed`（或 `output_item.done`）中的输出项原样放回 `input` 数组发给上游。
- GitHub Copilot 上游会校验回传项的加密 ID 格式与签名（尤其搭配 `reasoning` 项的 `encrypted_content` 时）。
- 锁定并复用上游在 `output_item.added` 中亲自签发的**首个真实加密 ID**，既满足了下游 SDK 对流式生命周期内 ID 恒定的要求，又保证了该 ID 仍是合法的上游令牌（详见 [farion1231/cc-switch#8025](https://github.com/farion1231/cc-switch/pull/8025) 的二次修复教训）。

### 3.3 五条实现硬约束

| # | 约束 | 设计应对 |
| --- | --- | --- |
| 1 | **严禁破坏其他协议字段** | 使用 `map[string]any` 原地仅修改 `item.id`、`item_id` 与 `response.output[i].id`；`call_id`、`encrypted_content`、`phase`、`sequence_number`、`usage` 等字段分毫不改 |
| 2 | **保持 JSON 数值精度与字符原貌** | 解码使用 `dec.UseNumber()` 防止 64 位整数转 `float64` 精度丢失；编码使用 `enc.SetEscapeHTML(false)` 防止增量文本中的 `<`、`>`、`&` 被转义为 `\u003c` 等 |
| 3 | **零改写时逐字节无损透传** | 维护 `changed` 布尔标记；若当前行无需替换 ID（例如上游本身 ID 已稳定，或该事件无 `item_id`），直接返回原始 `line` 字符串，不经过重编码 |
| 4 | **保留 `data:` 前缀空格风格** | 区分 `data: {...}` 与 `data:{...}`，重编码后还原原始前缀 |
| 5 | **终结事件的 `data:` 行不可被跳过** | SSE 中 `event: response.completed` 先于 `data: {...}` 到达。必须在读到终结 `event:` 行时仅置位 `inTerminationEvent = true`，待后续 `data:` 行经过 `stabilizer.normalizeLine` 改写并写出、直到遇到事件边界空行（`line == ""`）刷出缓冲后再 `break` |

> **关于约束 5 的特别说明**：
> 改动前，`streamResponse` 在读到 `event: response.completed` 行时立即写出该行并直接 `break` 循环，导致紧随其后的 `data: {"type":"response.completed","response":{...}}` 根本未被读取和转发给客户端！将退出时机推迟到终结事件的边界空行（`if isResponses && inTerminationEvent && line == ""`），同时修复了终结事件负载被截断的缺陷，并确保 `response.completed` 快照中的 `response.output[i].id` 也能完成稳定化。

---

## 4. 代码实现

改动集中在 `proxy/stream.go`。

### 4.1 `streamResponse` 主循环（`proxy/stream.go:70-150`）

```go
// streamResponse streams the SSE response line by line.
// endpoint is used to select the correct termination strategy.
func (h *Handler) streamResponse(w http.ResponseWriter, body io.ReadCloser, endpoint string) error {
	scanner := bufio.NewScanner(body)

	// Increase buffer size to handle large SSE lines (default is 64KB, increase to 1MB)
	buf := make([]byte, 0, 64*1024)
	scanner.Buffer(buf, 1024*1024)

	flusher, canFlush := w.(http.Flusher)
	isResponses := endpoint == "/responses"
	var stabilizer *responsesItemIDStabilizer
	if isResponses {
		stabilizer = newResponsesItemIDStabilizer()
	}

	var currentEventType string
	var inTerminationEvent bool

	for scanner.Scan() {
		line := scanner.Text()

		if isResponses {
			if isResponsesTerminationEvent(line) {
				slog.Debug("stream termination event", "endpoint", endpoint, "event", strings.TrimSpace(line))
				inTerminationEvent = true
			}
			if trimmed := strings.TrimSpace(line); strings.HasPrefix(trimmed, "event:") {
				currentEventType = strings.TrimSpace(strings.TrimPrefix(trimmed, "event:"))
			}
			if stabilizer != nil {
				line = stabilizer.normalizeLine(line, currentEventType)
			}
		}

		// Write the line
		if _, err := io.WriteString(w, line); err != nil {
			return err
		}
		if _, err := io.WriteString(w, "\n"); err != nil {
			return err
		}

		// SSE events are delimited by blank lines; flush at event boundaries
		if line == "" {
			currentEventType = ""
			if canFlush {
				flusher.Flush()
			}
			if isResponses && inTerminationEvent {
				break
			}
		}

		// Chat Completions: terminate on data: [DONE]
		// Skip this check for the Responses API — it uses event-based
		// termination and may send data: [DONE] before response.completed.
		if !isResponses && strings.TrimSpace(line) == "data: [DONE]" {
			slog.Debug("stream done", "endpoint", endpoint)
			if canFlush {
				flusher.Flush()
			}
			break
		}
	}

	if canFlush {
		flusher.Flush()
	}

	if err := scanner.Err(); err != nil {
		return err
	}

	return nil
}
```

### 4.2 `responsesItemIDStabilizer` 归一化器（`proxy/stream.go:152-259`）

```go
// responsesItemIDStabilizer pins each output item's ID to the first upstream-issued
// ID seen for its output_index across a /responses SSE stream. GitHub Copilot
// rotates encrypted Base64 item IDs across output_item.added, delta, and
// output_item.done events, which breaks strict Responses API clients (such as
// @ai-sdk/openai / OpenCode and Codex) that correlate stream parts by item_id.
type responsesItemIDStabilizer struct {
	byOutputIndex map[int]string
}

func newResponsesItemIDStabilizer() *responsesItemIDStabilizer {
	return &responsesItemIDStabilizer{
		byOutputIndex: make(map[int]string),
	}
}

func (s *responsesItemIDStabilizer) stabilizeID(outputIndex int, id *string) bool {
	if *id == "" {
		return false
	}
	if stable, ok := s.byOutputIndex[outputIndex]; ok {
		if *id == stable {
			return false
		}
		*id = stable
		return true
	}
	s.byOutputIndex[outputIndex] = *id
	return false
}

func (s *responsesItemIDStabilizer) normalizeLine(line string, eventHeaderType string) string {
	payload, ok := strings.CutPrefix(line, "data:")
	if !ok {
		return line
	}
	prefix := "data:"
	if strings.HasPrefix(payload, " ") {
		prefix = "data: "
		payload = payload[1:]
	}
	trimmed := strings.TrimSpace(payload)
	if trimmed == "" || trimmed == "[DONE]" {
		return line
	}

	var ev map[string]any
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&ev); err != nil {
		return line
	}

	evType, _ := ev["type"].(string)
	if evType == "" {
		evType = eventHeaderType
	}
	if evType == "response.created" {
		clear(s.byOutputIndex)
	}

	changed := false
	if idx, hasIdx := asNonNegInt(ev["output_index"]); hasIdx {
		if itemMap, ok := ev["item"].(map[string]any); ok {
			if id, ok := itemMap["id"].(string); ok && id != "" {
				if s.stabilizeID(idx, &id) {
					itemMap["id"] = id
					changed = true
				}
			}
		}
		if itemID, ok := ev["item_id"].(string); ok && itemID != "" {
			if s.stabilizeID(idx, &itemID) {
				ev["item_id"] = itemID
				changed = true
			}
		}
	}

	if respMap, ok := ev["response"].(map[string]any); ok {
		if outputSlice, ok := respMap["output"].([]any); ok {
			for i, rawItem := range outputSlice {
				if itemMap, ok := rawItem.(map[string]any); ok {
					if id, ok := itemMap["id"].(string); ok && id != "" {
						if s.stabilizeID(i, &id) {
							itemMap["id"] = id
							changed = true
						}
					}
				}
			}
		}
	}

	if !changed {
		return line
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(ev); err != nil {
		return line
	}
	return prefix + string(bytes.TrimRight(buf.Bytes(), "\n"))
}

func asNonNegInt(v any) (int, bool) {
	switch n := v.(type) {
	case json.Number:
		i, err := n.Int64()
		if err != nil || i < 0 {
			return 0, false
		}
		return int(i), true
	case float64:
		if n < 0 {
			return 0, false
		}
		return int(n), true
	case int:
		if n < 0 {
			return 0, false
		}
		return n, true
	default:
		return 0, false
	}
}
```

### 4.3 改写前后数据流对比

以 `output_index = 0` 的单条消息流为例：

| SSE 事件阶段 | 上游原始字段 | 代理改写后字段 | 是否重编码 |
| --- | --- | --- | --- |
| `response.output_item.added` | `item.id = "copilot_added_b64"` | `item.id = "copilot_added_b64"`（记录 `byOutputIndex[0]`） | 否（原样透传） |
| `response.content_part.added` | `item_id = "copilot_part_b64"` | `item_id = "copilot_added_b64"` | 是 |
| `response.output_text.delta` | `item_id = "in5L2AUdsf_rotated_b64"` | `item_id = "copilot_added_b64"` | 是 |
| `response.output_text.done` | `item_id = "copilot_text_done_b64"` | `item_id = "copilot_added_b64"` | 是 |
| `response.content_part.done` | `item_id = "copilot_part_done_b64"` | `item_id = "copilot_added_b64"` | 是 |
| `response.output_item.done` | `item.id = "copilot_done_b64"` | `item.id = "copilot_added_b64"` | 是 |
| `response.completed` | `response.output[0].id = "copilot_snapshot_b64"` | `response.output[0].id = "copilot_added_b64"` | 是 |

---

## 5. `output_index` 与 `item` 的坐标系关系及多轮会话实测

### 5.1 三层坐标系与双键设计

在 OpenAI Responses API（`/v1/responses`）中，单次响应是一个三层嵌套容器：

1. **第 0 层（`response`）**：整次模型响应，包含有序数组 `response.output: Item[]`。
2. **第 1 层（`output_index` ↔ `item`）**：`response.output[output_index]` 即第 `output_index` 个输出项（`reasoning`、`message` 或 `function_call`）。**`output_index` 是该 `item` 在 `response.output[]` 数组中的 0-based 下标（门牌号），`item` 是住在该槽位里的对象本身**。
3. **第 2 层（`content_index` / `summary_index`）**：当 `item` 为 `message` 或 `reasoning` 时，其内部子块数组的 0-based 下标。

流式 SSE 事件分为**生命周期事件**（携带完整 `item: {"id": "..."}` 对象，如 `output_item.added` / `output_item.done`）与**增量分片事件**（只携带扁平指针 `output_index` + `item_id`，如 `output_text.delta` / `function_call_arguments.delta`）。当 GitHub Copilot 上游违反“同一 `output_index` 下 `item_id` 恒定”的不变量时，由于 `output_index` 在物理上无法漂移，方案 A 以 **`output_index` 作为可信主键（Key）**、以首次 `output_item.added` 中的 **`item.id` 作为稳定化目标值（Value）**，即可将后续所有被上游篡改的 `item_id` / `item.id` 还原。

### 5.2 多输出项（`reasoning` + `function_call`）与多轮回传真机实测

在本地 `copilot2api` 容器（`gpt-5.3-codex`）上执行多轮实测：

- **场景 A（Codex CLI / OpenAI SDK / OpenCode `store: false` 完整 `output` 项回传）**：Turn 2 请求体携带经方案 A 稳定化后的 `ID_added` 与原始 `encrypted_content`，上游校验 `id` 的加密前缀（`rs...`）及 `encrypted_content` 签名通过，返回 **`HTTP 200 OK`**。对照测试显示，若代理将 `id` 改写为伪造短 ID（如 `item_0`），上游直接返回 **`400 Bad Request: Invalid 'input[1].id': 'item_0'. Expected an ID that begins with 'rs'.`**——实证了方案 A 保留真实上游首发 ID 的必要性。
- **场景 B（`@ai-sdk/openai` 默认 `store != false` 发送 `item_reference` 或 `previous_response_id`）**：由于 GitHub Copilot `/responses` 上游是无状态网关（不持久化服务端会话或单个 `item`），无论是否开启方案 A，发送 `{"type": "item_reference", "id": "..."}` 或 `previous_response_id` 均会被上游拒绝（`400 invalid_request_body` / `previous_response_id is not supported`）。

### 5.3 下游客户端（OpenCode / Codex CLI / OpenAI SDK）风险与演进矩阵

| 风险项 | 触发客户端与条件 | 方案 A 当前表现 | 后续演进建议 |
| --- | --- | --- | --- |
| **1. 上游无状态拒绝 `item_reference` / `previous_response_id`** | OpenCode（`@ai-sdk/openai`）未显式设置 `store: false`，在 Turn 2 发送 `{"type": "item_reference"}` | 拦截与否均返回 `400 invalid_request_body`（上游无状态限制，非方案 A 引入） | 客户端配置 `providerOptions.openai.store = false`；或代理层增加短时 LRU 缓存将 `item_reference` 展开为完整项 |
| **2. `/responses` → `/chat/completions` 转换路径契约残缺** | 请求不支持原生 `/responses` 的模型（如 `claude-*`）并触发 `proxy/convert.go` 回退 | 合成 SSE 流缺少 `item_id`、`output_item.done`，且 `response.completed.output` 为空数组 `[]` | 在 `convert.go` 中补齐固定 `item_id`、`output_item.done` 事件及完整的 `response.completed.output` 数组 |
| **3. `normalizeLine` 的结构前提假设** | 上游异常先发 `delta` 后发 `added`，或 `response.completed.output[]` 下标与流式 `output_index` 错位 | 锁定首个非空 ID，严格遵循 OpenAI 规范中 `output_index == i` 的不变量 | 当前真实上游完全满足；极端场景可增加按 `type` + `call_id` 的二级兜底匹配 |
| **4. `bufio.Scanner` 单行 1MB 缓冲区上限** | 超长 `encrypted_content` 或超大 `function_call` 参数使单行 `data:` 超过 1MB | 保持原有 `maxScannerBufferSize = 1MB` | 若出现超大单行负载，可将 `scanner.Buffer` 上限提升至 4MB–8MB |

---

## 6. 测试验证

在 `proxy/stream_test.go` 中新增了 3 组针对 `/responses` 流式 `item_id` 稳定化的单元测试，并与既有测试一同验证：

| 测试用例 | 验证目标与断言 |
| --- | --- |
| `TestStreamResponse_Responses_StabilizesRotatingMessageItemIDs` | 模拟单条 `message` 在 `output_item.added`、`content_part.added`、`output_text.delta`、`output_text.done`、`content_part.done`、`output_item.done`、`response.completed` 全流程每次轮换 Base64 ID；断言全部统一为首次 `copilot_added_b64`，保留 `phase: "commentary"`，且含 `<world> & friends` 的文本不被 HTML 转义 |
| `TestStreamResponse_Responses_InterleavedOutputIndicesPreserveSeparateIDsAndCallID` | 模拟 `output_index` 0（`message`）、1（`reasoning`）、2（`function_call`）三个输出项交错到达并乱序完成；断言各自锁定到 `msg_start`、`rs_start`、`fc_start` 互不串扰，且 `call_id: "call_1"` 与 `encrypted_content: "upstream-signed-reasoning"` 完好无损 |
| `TestStreamResponse_Responses_UnchangedIDsPreservedVerbatim` | 当上游发出的 `item.id` / `item_id` 本身已一致时，包含 `: keepalive` 注释行、`id:`、`retry:` 以及带额外空格的 JSON 行均**逐字节完全一致**（零重编码破坏） |

运行测试结果：

```bash
$ go test -v ./proxy -run "TestStreamResponse"
=== RUN   TestStreamResponse_ChatCompletions_TerminatesOnDone
--- PASS: TestStreamResponse_ChatCompletions_TerminatesOnDone (0.00s)
=== RUN   TestStreamResponse_Responses_IgnoresPrematureDone
--- PASS: TestStreamResponse_Responses_IgnoresPrematureDone (0.00s)
=== RUN   TestStreamResponse_Responses_TerminatesOnIncomplete
--- PASS: TestStreamResponse_Responses_TerminatesOnIncomplete (0.00s)
=== RUN   TestStreamResponse_Responses_TerminatesOnFailed
--- PASS: TestStreamResponse_Responses_TerminatesOnFailed (0.00s)
=== RUN   TestStreamResponse_Responses_TerminatesOnError
--- PASS: TestStreamResponse_Responses_TerminatesOnError (0.00s)
=== RUN   TestStreamResponse_Responses_StabilizesRotatingMessageItemIDs
--- PASS: TestStreamResponse_Responses_StabilizesRotatingMessageItemIDs (0.00s)
=== RUN   TestStreamResponse_Responses_InterleavedOutputIndicesPreserveSeparateIDsAndCallID
--- PASS: TestStreamResponse_Responses_InterleavedOutputIndicesPreserveSeparateIDsAndCallID (0.00s)
=== RUN   TestStreamResponse_Responses_UnchangedIDsPreservedVerbatim
--- PASS: TestStreamResponse_Responses_UnchangedIDsPreservedVerbatim (0.00s)
PASS
ok  	copilot2api/proxy	0.233s

$ go test ./...
ok  	copilot2api/admin
ok  	copilot2api/anthropic
ok  	copilot2api/auth
ok  	copilot2api/gemini
ok  	copilot2api/internal/accounts
ok  	copilot2api/internal/models
ok  	copilot2api/internal/runtime
ok  	copilot2api/internal/sse
ok  	copilot2api/internal/stats
ok  	copilot2api/internal/types
ok  	copilot2api/internal/upstream
ok  	copilot2api/proxy
```

---

## 7. 交付与部署清单

- [x] `proxy/stream.go` —— 实现 `responsesItemIDStabilizer` 并接入 `streamResponse`（含终结事件完整转发修复）
- [x] `proxy/stream_test.go` —— 新增 3 个流式 `item_id` 稳定化单元测试与 `parseSSEDataEvents` 辅助函数
- [x] `docs/responses-stream-item-id-stabilization.html` —— 11 页 16:9 HTML 演示文稿（含 `output_index` ↔ `item` 坐标系、多轮实测与客户端风险矩阵），发布至 GitHub Pages
- [x] `CHANGELOG.md` / `CHANGELOG.zh-CN.md` —— 在 `Unreleased` / `未发布` 下记录 Bug 修复与文档条目
- [x] Docker 生产容器更新 —— 备份旧镜像为 `copilot2api-multiusers:rollback-pre-item-id`，基于当前代码重新构建 `copilot2api-multiusers:local` 并重建本机 `127.0.0.1:7777` 的 `copilot2api` 容器
