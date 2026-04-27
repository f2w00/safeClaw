# Agent 调用流程设计文档

## 变更记录表

| 版本 | 日期       | 变更内容           | 作者   |
|------|------------|--------------------|--------|
| v1.0 | 2026-04-24 | 初始版本 - Agent 调用流程总结 | AI Agent |

---

## 1. 整体架构

```
消息来源(飞书/钉钉/WebSocket等)
    │
    ▼
MessageBus (消息总线)
    │
    ▼
Loop.Run() ────────────────────────────────┐
    │                                      │
    ▼                                      │
processMessage()                           │
    │                                      │
    ├─▶ loadChannelAgentConfig()           │
    │   (加载渠道绑定的Agent配置)            │
    │                                      │
    ▼                                      │
MasterAgent.Process()                      │
    │                                      │
    ▼                                      │
interruptible.Process()                     │
    │                                      │
    ├─▶ 检查中断 ──▶ processInterrupted()  │
    │            (恢复执行)                  │
    │                                      │
    ▼                                      │
processNormal()                            │
    │                                      │
    ▼                                      │
ADK Runner.Run() / Resume()                │
    │                                      │
    ▼                                      │
迭代处理事件 (Tool Calls / LLM Response)    │
    │                                      │
    ▼                                      │
返回响应 ──────────────────────────────────┘
    │
    ▼
MessageBus.PublishOutbound()
    │
    ▼
发送回用户
```

---

## 2. 详细调用流程

### 2.1 消息进入 (`pkg/agent/run.go:21`)

**入口：** `Loop.Run(ctx context.Context) error`

```go
for l.running {
    msg, err := l.bus.ConsumeInbound(ctx)
    if err != nil {
        // 处理超时、取消等
        continue
    }
    l.processMessage(ctx, msg)
}
```

- Loop 持续从 `MessageBus` 消费入站消息
- 消息类型：`*bus.InboundMessage`
- 包含字段：Channel、ChatID、SenderID、Content、Metadata

---

### 2.2 消息处理 (`pkg/agent/run.go:50-171`)

**函数：** `processMessage(parentCtx context.Context, msg *bus.InboundMessage) error`

**执行步骤：**

1. **获取/创建 Session**
   ```go
   sessionKey := msg.SessionKey()
   sess := l.sessions.GetOrCreate(sessionKey)
   ```

2. **创建 Context**
   ```go
   ctx, cancel := context.WithCancel(parentCtx)
   sess.SetContext(ctx, cancel)
   ```

3. **设置 Trace 信息**
   ```go
   ctx = trace.WithTraceID(ctx, trace.NewTraceID())
   ctx = trace.WithSpanID(ctx, trace.NewSpanID())
   ctx = trace.WithSessionInfo(ctx, sessionKey, msg.Channel)
   ```

4. **触发事件**
   ```go
   l.hookManager.OnMessageReceived(ctx, msg)
   ```

5. **加载 Agent 配置**
   ```go
   ctx, err := l.loadChannelAgentConfig(ctx, msg)
   ```

6. **确保 Session 记录存在**
   ```go
   l.ensureSession(ctx, sessionKey, msg)
   ```

7. **调用 Master Agent**
   ```go
   response, err := l.masterAgent.Process(ctx, msg)
   ```

8. **发布响应**
   ```go
   outMsg := bus.NewOutboundMessage(msg.Channel, msg.ChatID, response)
   l.bus.PublishOutbound(outMsg)
   ```

---

### 2.3 加载 Agent 配置 (`pkg/agent/run.go:176-302`)

**函数：** `loadChannelAgentConfig(ctx context.Context, msg *bus.InboundMessage) (context.Context, error)`

**核心逻辑：**

1. **获取渠道信息**
   ```go
   channel, err := l.channelService.GetChannel(channelID)
   ```

2. **检查 Agent 绑定**
   - 如果未绑定 Agent：使用默认配置，清空 MCP Servers
   - 如果已绑定：加载 Agent 配置

3. **设置 AgentConfig 到 ContextBuilder**
   ```go
   config := &AgentConfig{
       IdentityContent: agentConfig.IdentityContent,  // IDENTITY.md
       SoulContent:     agentConfig.SoulContent,      // SOUL.md
       AgentsContent:   agentConfig.AgentsContent,    // AGENTS.md
       ToolsContent:    agentConfig.ToolsContent,     // TOOLS.md
       UserContent:     agentConfig.UserContent,      // USER.md
       HistoryMessages: agentConfig.HistoryMessages,
   }
   l.context.SetAgentConfig(config)
   ```

4. **注入上下文信息**
   ```go
   ctx = trace.WithChannelID(ctx, channelID)
   ctx = trace.WithChannelCode(ctx, channel.ChannelCode)
   ctx = trace.WithAgentCode(ctx, agent.AgentCode)
   ctx = trace.WithUserCode(ctx, agent.UserCode)
   ctx = trace.WithEnableThinkingProcess(ctx, agent.EnableThinkingProcess)
   ```

5. **加载 MCP Servers**
   ```go
   mcpServers, _ := l.mcpService.GetAgentMCPServersWithBinding(agent.AgentCode)
   l.context.SetMCPServers(mcpServerInfos)
   ```

6. **注入配置工具上下文**
   ```go
   cfgCtx := &configtools.AgentConfigContext{
       UserCode:    agent.UserCode,
       AgentCode:   agent.AgentCode,
       ChannelCode: channel.ChannelCode,
   }
   ctx = configtools.WithAgentConfigContext(ctx, cfgCtx)
   ```

---

### 2.4 Master Agent 处理 (`pkg/agent/master_agent.go:149-168`)

**函数：** `MasterAgent.Process(ctx context.Context, msg *bus.InboundMessage) (string, error)`

```go
func (m *MasterAgent) Process(ctx context.Context, msg *bus.InboundMessage) (string, error) {
    buildMessagesFunc := func(history []*schema.Message, userInput, channel, chatID string) []*schema.Message {
        systemPrompt := m.context.BuildSystemPrompt()
        return BuildMessageList(systemPrompt, history, userInput, channel, chatID)
    }
    return m.interruptible.Process(ctx, msg, buildMessagesFunc)
}
```

- 构建系统提示词：`m.context.BuildSystemPrompt()`
- 构建消息列表：合并历史消息 + 用户当前输入
- 委托给 `interruptible.Process()`

---

### 2.5 中断检查与处理 (`pkg/agent/interruptible.go:161-214`)

**函数：** `interruptible.Process(ctx, msg, buildMessagesFunc) (string, error)`

**两种路径：**

#### 路径 A：存在待处理中断
```go
if pendingInterrupt := i.interruptManager.GetPendingInterrupt(sessionKey); pendingInterrupt != nil {
    return i.processInterrupted(ctx, sess, msg, pendingInterrupt, buildMessagesFunc)
}
```

**中断恢复流程 (`processInterrupted`)：**
1. 提交用户响应：`interruptManager.SubmitUserResponse(response)`
2. 构建恢复参数：`adk.ResumeParams`
3. 恢复执行：`i.Resume(ctx, checkpointID, resumeParams, resumeMsg)`
4. 清理中断：`interruptManager.ClearInterrupt()`

#### 路径 B：正常处理
```go
history := i.sessions.GetHistory(ctx, sessionKey, historyWindow)
messages := buildMessagesFunc(history, msg.Content, msg.Channel, msg.ChatID)
response, err := i.processNormal(ctx, messages, checkpointID, msg)
```

---

### 2.6 正常处理流程 (`pkg/agent/interruptible.go:286-327`)

**函数：** `processNormal(ctx, messages, checkpointID, msg) (string, error)`

```go
iter := i.adkRunner.Run(ctx, messages, adk.WithCheckPointID(checkpointID))

for {
    event, ok := iter.Next()
    if !ok { break }
    
    if event.Err != nil {
        return "", fmt.Errorf("执行失败: %w", event.Err)
    }
    
    if event.Output != nil && event.Output.MessageOutput != nil {
        msgOutput, _ := event.Output.MessageOutput.GetMessage()
        response = msgOutput.Content
    }
    
    lastEvent = event
}

// 检查是否被中断
if lastEvent.Action != nil && lastEvent.Action.Interrupted != nil {
    return "", i.handleInterrupt(msg, checkpointID, checkpointID, lastEvent)
}
```

**ADK Runner 执行特点：**
- 使用 `cloudwego/eino/adk` 框架
- 支持工具调用（Tool Calling）
- 支持多轮对话
- 支持中断与恢复（Checkpoint 机制）

---

### 2.7 中断处理 (`pkg/agent/interruptible.go:384-447`)

**函数：** `handleInterrupt(msg, checkpointID, originalCheckpointID, event) error`

**中断类型：**
1. **AskUser 中断**：Agent 需要询问用户
2. **其他中断**：工具需要用户确认等

**处理步骤：**
```go
// 1. 解析中断信息
interruptCtx := event.Action.Interrupted.InterruptContexts[0]
question := info.Question
options := info.Options

// 2. 注册中断到管理器
i.interruptManager.HandleInterrupt(&interrupt.InterruptInfo{
    CheckpointID: checkpointID,
    InterruptID:  interruptCtx.ID,
    Channel:      msg.Channel,
    ChatID:       msg.ChatID,
    Question:     question,
    Options:      options,
    SessionKey:   msg.SessionKey(),
    IsAskUser:    isAskUser,
})

// 3. 返回中断错误（包含 checkpointID 和 interruptID）
return fmt.Errorf("INTERRUPT:%s:%s", checkpointID, interruptID)
```

---

## 3. 关键组件说明

### 3.1 Loop (`pkg/agent/loop.go`)

**职责：**
- 消息循环的主控制器
- 管理 Master Agent、工具注册、服务依赖
- 协调消息处理流程

**核心字段：**
```go
type Loop struct {
    bus              *bus.MessageBus
    masterAgent      *MasterAgent
    context          *ContextBuilder
    sessions         *session.Manager
    tools            *tools.Registry
    channelService   service.ChannelService
    agentService     agentsvc.Service
    sessionService   service.SessionService
    mcpService       mcpsvc.Service
    mcpManager       *mcp.Manager
    interruptManager *interrupt.Manager
    hookManager      *hooks.HookManager
}
```

---

### 3.2 MasterAgent (`pkg/agent/master_agent.go`)

**职责：**
- 统一的 Agent 入口
- 构建系统提示词和消息列表
- 委托给 `interruptible` 处理具体执行

**配置：**
```go
type MasterAgentConfig struct {
    ConfigLoader    LLMConfigLoader
    Workspace       string
    Tools           []tool.BaseTool
    Logger          *zap.Logger
    Sessions        *session.Manager
    Bus             *bus.MessageBus
    Context         *ContextBuilder
    InterruptMgr    *interrupt.Manager
    CheckpointStore compose.CheckPointStore
    MaxIterations   int
    RegisteredTools []string
    HookManager     *hooks.HookManager
}
```

---

### 3.3 interruptible (`pkg/agent/interruptible.go`)

**职责：**
- 提供中断处理、恢复执行能力
- 管理 ADK Runner 的生命周期
- 处理历史消息转换

**核心方法：**
- `Process()` - 统一处理入口
- `processNormal()` - 正常执行
- `processInterrupted()` - 中断恢复
- `Resume()` - 恢复执行
- `handleInterrupt()` - 处理中断事件

---

### 3.4 MessageBus (`pkg/bus/`)

**职责：**
- 消息队列管理
- 入站消息消费：`ConsumeInbound(ctx)`
- 出站消息发布：`PublishOutbound(msg)`

**消息类型：**
```go
type InboundMessage struct {
    Channel    string
    ChatID     string
    SenderID   string
    Content    string
    Metadata   map[string]interface{}
}

type OutboundMessage struct {
    Channel  string
    ChatID   string
    Content  string
    Metadata map[string]interface{}
}
```

---

## 4. 配置加载流程详解

### 4.1 Agent 配置内容

从数据库 `agents` 表加载的配置项：

| 配置项 | 数据库字段 | 对应文件 | 用途 |
|--------|-----------|----------|------|
| Identity | `identity_content` | IDENTITY.md | Agent 身份信息（名称、头像、气质） |
| Soul | `soul_content` | SOUL.md | Agent 灵魂/个性定义 |
| Agents | `agents_content` | AGENTS.md | Agent 指令配置 |
| Tools | `tools_content` | TOOLS.md | 工具本地备注/环境配置 |
| User | `user_content` | USER.md | 用户信息（主人偏好） |
| History | `history_messages` | - | 历史消息数量配置 |

### 4.2 系统提示词构建

**入口：** `ContextBuilder.BuildSystemPrompt()`

**组成：**
1. IDENTITY.md 内容
2. SOUL.md 内容
3. AGENTS.md 内容
4. TOOLS.md 内容
5. USER.md 内容
6. 可用工具列表
7. MCP Servers 信息

---

## 5. 中断与恢复机制

### 5.1 中断类型

**AskUser 中断：**
- Agent 调用 `askuser` 工具询问用户
- 中断信息包含：问题、选项
- 用户回复后恢复执行

**其他中断：**
- 工具需要用户确认
- 安全检查中断等

### 5.2 Checkpoint 机制

**用途：** 保存执行状态，支持中断恢复

**实现：**
```go
checkpointID := fmt.Sprintf("%s_%d", sessionKey, time.Now().UnixNano())
iter := i.adkRunner.Run(ctx, messages, adk.WithCheckPointID(checkpointID))
```

**恢复：**
```go
resumeParams := &adk.ResumeParams{
    Targets: map[string]any{
        pendingInterrupt.InterruptID: resumePayload,
    },
}
iter, err := i.adkRunner.ResumeWithParams(ctx, checkpointID, resumeParams)
```

---

## 6. 错误处理

### 6.1 中断错误

**标识：** 错误前缀 `INTERRUPT:`

```go
var interruptErrorPrefix = "INTERRUPT:"

if IsInterruptError(err) {
    // 不视为失败，等待用户回复
    return nil
}
```

### 6.2 上下文取消

**场景：** 用户主动取消对话

```go
if ctx.Err() == context.Canceled {
    outMsg := bus.NewOutboundMessage(msg.Channel, msg.ChatID, "对话已取消")
    l.bus.PublishOutbound(outMsg)
    return nil
}
```

### 6.3 普通错误

**处理：** 发送错误消息给用户

```go
outMsg.Content = fmt.Sprintf("抱歉，处理消息时遇到错误: %v", err)
l.bus.PublishOutbound(outMsg)
```

---

## 7. 事件与 Hook 系统

### 7.1 Hook 事件触发点

1. **消息接收：** `hookManager.OnMessageReceived(ctx, msg)`
2. **Prompt 提交：** `hookManager.OnPromptSubmitted(ctx, content, messages, sessionKey)`
3. **工具调用：** 通过 `HookableTool` 包装触发
4. **LLM 调用：** 通过 `EinoCallback` 桥接触发

### 7.2 事件类型

- `MessageReceived` - 消息接收
- `PromptSubmitted` - Prompt 提交
- `ToolStart` / `ToolEnd` / `ToolError` - 工具执行
- `LLMCallStart` / `LLMCallEnd` / `LLMCallError` - LLM 调用
- `ThinkingProcess` - 思考过程（可配置）

---

## 8. 会话管理

### 8.1 Session 生命周期

1. **获取/创建：** `sessions.GetOrCreate(sessionKey)`
2. **数据库记录：** `sessionService.CreateSession()` 或 `TouchSession()`
3. **Context 绑定：** `sess.SetContext(ctx, cancel)`
4. **历史管理：** `sessions.GetHistory()` / `sessions.AddMessage()`

### 8.2 SessionKey 生成

**规则：** 基于 Channel + ChatID

```go
func (msg *InboundMessage) SessionKey() string {
    return fmt.Sprintf("%s:%s", msg.Channel, msg.ChatID)
}
```

---

## 9. 总结

Agent 调用流程是一个**基于消息驱动、支持中断恢复**的异步处理系统：

1. **消息驱动：** 通过 MessageBus 解耦消息接收与处理
2. **配置动态加载：** 每次消息处理时从数据库加载最新 Agent 配置
3. **中断机制：** 使用 Checkpoint + Resume 实现可中断、可恢复的 Agent 执行
4. **事件驱动：** 通过 Hook 系统实现可观测性和扩展性
5. **多租户隔离：** 通过 UserCode/AgentCode/ChannelCode 实现数据隔离

**关键设计原则：**
- 使用 `cloudwego/eino/adk` 框架管理 Agent 执行
- 通过 Context 传递全链路信息（TraceID、SessionKey、Agent配置等）
- 工具调用通过 Hook 系统实现事件通知
- 中断恢复通过 Checkpoint 机制实现状态保存
