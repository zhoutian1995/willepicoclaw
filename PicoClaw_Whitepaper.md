# PicoClaw 产品技术白皮书

> **版本**: v1.0  
> **日期**: 2026-02-13  
> **作者**: AI Assistant  

---

## 目录

1. [产品概述](#1-产品概述)
2. [技术架构](#2-技术架构)
3. [核心功能](#3-核心功能)
4. [应用场景](#4-应用场景)
5. [市场分析](#5-市场分析)
6. [开发指南](#6-开发指南)
7. [竞品对比](#7-竞品对比)
8. [未来展望](#8-未来展望)

---

## 1. 产品概述

### 1.1 什么是 PicoClaw

**PicoClaw** 是一款超轻量级个人 AI 助手，基于 Go 语言从头重构，灵感来源于 [nanobot](https://github.com/HKUDS/nanobot) 项目。它专为资源受限的嵌入式设备设计，能够在 $10 的硬件上运行，内存占用不足 10MB。

### 1.2 核心定位

| 维度 | 定位 |
|------|------|
| **形态** | 边缘 AI Agent 网关 |
| **用户** | 个人用户、IoT 开发者、硬件厂商 |
| **优势** | 超低资源占用、极简部署、多平台支持 |
| **竞品差异** | 相比 OpenClaw（TypeScript）内存降低 99%，启动速度提升 400 倍 |

### 1.3 关键指标

```
┌─────────────────────────────────────────────────────────────┐
│ 性能指标对比                                                 │
├─────────────────┬──────────────┬──────────────┬─────────────┤
│ 项目            │ OpenClaw     │ NanoBot      │ PicoClaw    │
├─────────────────┼──────────────┼──────────────┼─────────────┤
│ 语言            │ TypeScript   │ Python       │ Go          │
│ 内存占用        │ >1GB         │ >100MB       │ <10MB       │
│ 启动时间(0.8GHz)│ >500秒       │ >30秒        │ <1秒        │
│ 硬件成本        │ Mac Mini $599│ ~$50 SBC     │ $10 SBC     │
│ 架构支持        │ x86/ARM64    │ x86/ARM      │ x86/ARM/RISC-V│
└─────────────────┴──────────────┴──────────────┴─────────────┘
```

---

## 2. 技术架构

### 2.1 整体架构

```
┌─────────────────────────────────────────────────────────────────┐
│                         用户交互层                               │
│  Telegram │ Discord │ WhatsApp │ Feishu │ QQ │ DingTalk │ Slack│
└─────────────────────────┬───────────────────────────────────────┘
                          │
                    ┌─────▼─────┐
                    │ Channel   │  消息渠道管理（多协议适配）
                    │ Manager   │
                    └─────┬─────┘
                          │
                    ┌─────▼─────┐
                    │MessageBus │  消息总线（解耦、异步、高吞吐）
                    │  (100缓冲)│
                    └─────┬─────┘
                          │
┌─────────────────────────┼───────────────────────────────────────┐
│                         │         核心逻辑层                    │
│   ┌─────▼─────┐   ┌─────▼─────┐   ┌─────▼─────┐               │
│   │ AgentLoop │   │Context    │   │ Session   │               │
│   │ (Agent循环)│   │Builder    │   │ Manager   │               │
│   └─────┬─────┘   │(上下文构建)│   │(会话管理)  │               │
│         │         └───────────┘   └───────────┘               │
│   ┌─────▼─────┐                                               │
│   │ Tool      │                                               │
│   │ Registry  │  工具注册表（文件、Shell、搜索、Cron等）       │
│   └─────┬─────┘                                               │
└─────────┼─────────────────────────────────────────────────────┘
          │
    ┌─────▼─────┐   ┌───────────────┐   ┌──────────────┐
    │ Providers │   │ Local Tools   │   │ External APIs│
    │(LLM网关)  │   │(本地执行)     │   │(外部服务)    │
    ├───────────┤   ├───────────────┤   ├──────────────┤
    │• OpenAI   │   │• File R/W     │   │• Brave Search│
    │• Claude   │   │• Shell Exec   │   │• Groq Voice │
    │• Zhipu    │   │• Web Fetch    │   │              │
    │• Gemini   │   │• Cron Jobs    │   │              │
    │• OpenRouter│   │• Subagents   │   │              │
    └───────────┘   └───────────────┘   └──────────────┘
```

### 2.2 核心模块详解

#### 2.2.1 Agent Loop（代理循环）

Agent Loop 是 PicoClaw 的核心引擎，采用经典的 **ReAct（Reasoning + Acting）** 模式：

```
┌────────────────────────────────────────────────────┐
│                   Agent Loop 流程                   │
├────────────────────────────────────────────────────┤
│ 1. 接收消息 → 解析用户意图                          │
│     ↓                                              │
│ 2. 构建上下文 → 系统提示 + 历史对话 + Skills        │
│     ↓                                              │
│ 3. 调用 LLM → 获取回复或工具调用指令                │
│     ↓                                              │
│ 4. 执行工具 → File/Shell/Search/Cron               │
│     ↓                                              │
│ 5. 迭代循环 → 重复 3-4 直到获得最终答案（最多20次） │
│     ↓                                              │
│ 6. 返回响应 → 通过 MessageBus 发送给用户            │
└────────────────────────────────────────────────────┘
```

**关键设计：**
- **异步摘要**：当对话超过 20 条或 token 超阈值时，自动在后台生成摘要
- **多轮工具调用**：支持复杂的任务拆解，如 "创建一个定时任务，每天早上检查天气并发送给我"
- **会话隔离**：每个渠道用户有独立的会话上下文

#### 2.2.2 MessageBus（消息总线）

```go
// 简化版核心代码
type MessageBus struct {
    inbound  chan InboundMessage   // 输入队列，缓冲100
    outbound chan OutboundMessage  // 输出队列，缓冲100
    handlers map[string]MessageHandler
}
```

**设计要点：**
- 使用 Go Channel 实现，无锁、高吞吐
- 缓冲机制防止突发流量
- 支持 context 取消，优雅关闭

#### 2.2.3 工具系统（Tool System）

| 工具 | 功能 | 权限控制 |
|------|------|----------|
| `read_file` | 读取文件内容 | 可限制在工作目录 |
| `write_file` | 写入文件 | 可限制在工作目录 |
| `list_dir` | 列出目录 | 可限制在工作目录 |
| `exec` | 执行 Shell 命令 | 可限制在工作目录 |
| `web_search` | 网页搜索（Brave API） | - |
| `web_fetch` | 抓取网页内容 | 可限制内容长度 |
| `message` | 主动发送消息 | 需配置渠道 |
| `cron` | 定时任务管理 | - |
| `spawn` | 创建子代理 | - |
| `edit_file` | 智能文件编辑 | 可限制在工作目录 |

#### 2.2.4 会话管理（Session Manager）

```
会话数据结构：
├── Session ID: "telegram:123456"
├── History: []Message（完整对话历史）
├── Summary: string（自动生成的摘要）
└── Metadata: map（时间戳、token 计数等）

自动摘要机制：
1. 当历史消息 > 20 条 或 Token > 75% 上下文窗口
2. 后台 goroutine 调用 LLM 生成摘要
3. 保留最近 4 条消息 + 摘要作为新上下文
4. 实现无限长对话能力
```

### 2.3 为什么内存占用这么低？

| 技术选型 | 效果 | 对比 |
|---------|------|------|
| **Go 原生编译** | 静态二进制，无运行时 | Python/Node 需要解释器（50-200MB） |
| **零依赖架构** | 单文件运行，无动态库 | 传统方案依赖管理（node_modules等） |
| **Channel 通信** | Go 原生 Channel，内存友好 | 线程池模型内存开销大 |
| **按需加载** | Skills 是 Markdown 文件 | 传统方案预加载所有模块 |
| **无本地模型** | LLM 推理在云端 | Ollama/llama.cpp 本地模型占用 4GB+ |
| **精简功能** | 只保留核心工具集 | OpenClaw 功能丰富但臃肿 |

### 2.4 技术栈

```
语言：Go 1.25+

核心依赖：
├── github.com/mymmrac/telego          # Telegram Bot API
├── github.com/bwmarrin/discordgo      # Discord API
├── github.com/openai/openai-go/v3     # OpenAI API
├── github.com/anthropics/anthropic-sdk-go # Claude API
├── github.com/chzyer/readline         # 交互式 CLI
├── github.com/adhocore/gronx           # Cron 表达式解析
└── github.com/gorilla/websocket       # WebSocket 支持

构建工具：
├── Make                                # 构建脚本
├── Docker                              # 容器化部署
└── GitHub Actions                      # CI/CD
```

---

## 3. 核心功能

### 3.1 多渠道接入

支持所有主流 IM 平台：

| 渠道 | 接入难度 | 特点 |
|------|---------|------|
| **Telegram** | ⭐ 简单 | Bot Token 即可，推荐首选 |
| **Discord** | ⭐ 简单 | 需 Bot Token + Intent 配置 |
| **QQ** | ⭐ 简单 | 需开放平台 AppID/AppSecret |
| **钉钉** | ⭐⭐ 中等 | 企业内部应用，需审批 |
| **飞书** | ⭐⭐ 中等 | 加密机制，配置稍复杂 |
| **Slack** | ⭐ 简单 | Socket Mode，企业常用 |
| **WhatsApp** | ⭐⭐ 中等 | 需 Web 桥接服务 |
| **MaixCAM** | ⭐⭐⭐ 困难 | 嵌入式设备专用通道 |

### 3.2 LLM 提供商支持

| 提供商 | 类型 | 特点 |
|--------|------|------|
| **OpenRouter** | 聚合平台 | 一次接入，多模型切换 |
| **智谱 AI (Zhipu)** | 国内 | 访问快，中文优化好 |
| **Anthropic Claude** | 国际 | 代码能力强，长上下文 |
| **OpenAI** | 国际 | GPT-4，功能全面 |
| **Google Gemini** | 国际 | 免费额度多 |
| **Groq** | 国际 | 推理速度快，送 Whisper 语音 |
| **vLLM/Local** | 私有 | 本地部署，完全离线 |

### 3.3 工具能力

#### 3.3.1 文件系统操作

```
能力：
- 读取/写入/编辑任意文本文件
- 列出目录内容
- 支持工作目录限制（安全沙箱）

示例：
User: "读取 ~/projects/app/main.py"
→ PicoClaw 读取文件并返回内容

User: "把第 10 行改成 print('Hello')"
→ PicoClaw 智能定位修改
```

#### 3.3.2 Shell 命令执行

```
能力：
- 执行任意 Shell 命令
- 捕获 stdout/stderr
- 支持超时控制
- 可限制在工作目录执行

示例：
User: "查看当前目录有哪些文件"
→ ls -la

User: "检查服务器磁盘空间"
→ df -h
```

#### 3.3.3 网页搜索与抓取

```
能力：
- Brave Search API 搜索
- 抓取网页 Markdown 内容
- 支持内容长度限制

示例：
User: "搜索最近的 AI 新闻"
→ Brave Search → 返回 Top 5 结果

User: "打开这篇技术博客，总结要点"
→ Web Fetch → LLM 摘要 → 返回
```

#### 3.3.4 定时任务（Cron）

```
能力：
- Cron 表达式（如 "0 9 * * *" 每天 9 点）
- 间隔执行（如 "每 2 小时"）
- 一次性提醒（如 "10 分钟后提醒我"）
- 任务持久化存储

示例：
User: "每天早上 9 点给我发天气和新闻"
→ PicoClaw 创建定时任务
→ 自动触发 Agent 执行
→ 结果发送到用户渠道
```

#### 3.3.5 子代理（Spawn）

```
能力：
- 创建独立子 Agent 执行复杂任务
- 子代理有独立的上下文和工具集
- 支持并发执行

示例：
User: "帮我分析项目代码，找出所有 TODO"
→ Spawn 子代理
→ 子代理并行扫描多个文件
→ 汇总结果返回
```

### 3.4 技能系统（Skills）

Skills 是可扩展的能力模块，以 Markdown 文件形式存在：

```
Skill 文件结构：
skills/weather/
├── SKILL.md              # 技能定义（提示词 + 工具描述）
└── config.json           # 技能配置

SKILL.md 示例：
---
name: weather
version: 1.0.0
description: 获取天气信息
tools:
  - web_search
prompt: |
  你是一个天气助手。用户询问天气时：
  1. 使用 web_search 搜索 "城市名 天气"
  2. 提取温度、天气状况、空气质量
  3. 用友好方式回复用户
---

安装方式：
picoclaw skills install user/repo/skill-name
```

**内置技能：**
- Weather（天气查询）
- News（新闻摘要）
- Stock（股票查询）
- Calculator（计算器）

---

## 4. 应用场景

### 4.1 个人自动化助手

```
场景：智能家居控制
硬件：树莓派 Zero 2 W + PicoClaw

用户（在 Telegram）：
"我 10 分钟后到家，提前开空调到 26 度，
 打开客厅灯，顺便告诉我今天有什么新邮件"

PicoClaw 执行：
1. 调用 HomeKit API 开空调
2. 调用智能插座 API 开灯
3. 抓取 Gmail API 获取新邮件
4. 汇总结果发送给用户
```

### 4.2 边缘 AI 设备

```
场景：智能监控 + 语音交互
硬件：LicheeRV Nano + 麦克风 + 扬声器

实现：
├── 本地语音唤醒（关键词检测）
├── 麦克风录音 → Groq Whisper 转文字
├── 文字发送给 PicoClaw Agent
├── Agent 执行指令（查天气/控制设备）
└── 语音合成（TTS）回复

成本：$20 硬件 + 每月 ¥30 LLM API
```

### 4.3 儿童教育硬件

```
产品形态：带屏幕的学习平板
目标用户：3-12 岁儿童

核心功能：
├── AI 陪读：孩子问问题，AI 用简单语言回答
├── 作业辅导：拍照识别数学题，AI 一步步讲解
├── 英语对话：语音练习英语口语
├── 家长报告：每日学习记录推送到家长手机

差异化：
- 回答质量远高于小度/天猫精灵
- 家长可设置内容过滤和审计
- 数据私有化，不上传云端
```

### 4.4 老人关怀设备

```
产品形态：大按钮桌面设备
目标用户：独居老人

核心功能：
├── 一键呼叫子女（发送 Telegram/微信消息）
├── 用药提醒（定时任务）
├── 紧急求助（检测到异常自动告警）
├── 语音陪伴（聊天、讲故事、读新闻）
└── 健康监测（通过 MaixCAM 摄像头跌倒检测）

优势：
- 老人不需要学新 App，一个按钮搞定
- 子女远程查看老人状态
- 隐私可控，不用小米/阿里的云服务
```

### 4.5 开发者工具

```
场景：远程服务器管理
硬件：NanoKVM + PicoClaw

用户场景：
├── 远程查看服务器日志
│   → "帮我看一下 nginx error log 最新的 20 行"
├── 自动化运维
│   → "每天凌晨 3 点自动备份数据库并发邮件给我"
├── 故障排查
│   → "服务器 CPU 占用 100%，帮我找出是哪个进程"
└── 代码审查
    → "扫描 ~/projects 里所有项目的 TODO 注释"

适用人群：
- 运维工程师
- 独立开发者
- 小团队 CTO
```

### 4.6 企业轻量级 Bot

```
场景：企业内部助手
部署方式：Docker 容器，内网部署

功能：
├── 企业知识库问答
│   → 集成 Notion/Confluence API
├── 审批流程提醒
│   → 连接 OA 系统，定时提醒待办
├── IT 服务台
│   → 自动重启服务、清理日志
└── 会议室助手
    → 查询空闲会议室、预订、发送提醒

优势：
- 数据不出内网，安全合规
- 单二进制，IT 部门维护成本低
- 可对接企业现有的 IM（钉钉/飞书）
```

---

## 5. 市场分析

### 5.1 目标市场细分

```
┌─────────────────────────────────────────────────────────────┐
│                     市场规模估算                             │
├─────────────────────────────────────────────────────────────┤
│ 1. 消费者市场（ToC）                                          │
│    ├── 智能家居爱好者      ~100万 人（中国）                  │
│    ├── 极客/开发者         ~50万 人                          │
│    └── 儿童教育家长        ~5000万 人（目标转化 1%）          │
│                                                              │
│ 2. 企业市场（ToB）                                            │
│    ├── 中小企业 IT 自动化  ~10万 企业                        │
│    ├── 物联网厂商          ~1万 企业（方案集成）              │
│    └── 智能硬件创业公司    ~5000 家                          │
└─────────────────────────────────────────────────────────────┘
```

### 5.2 竞品分析

| 产品 | 类型 | 价格 | 优势 | 劣势 | PicoClaw 差异化 |
|------|------|------|------|------|----------------|
| **Claude Desktop** | 软件 | 免费/$20月 | 功能强大，代码能力顶尖 | 需要高端 PC/Mac，资源占用高 | 嵌入式运行，成本极低 |
| **OpenClaw** | 软件 | 免费 | TypeScript 生态丰富 | Node.js 依赖重，启动慢 | 内存降低 99%，启动快 400 倍 |
| **小爱同学** | 硬件 | ¥199-499 | 生态丰富，价格低 | AI 能力弱，广告多 | 用 GPT/Claude，回答质量高 |
| **天猫精灵** | 硬件 | ¥199-399 | 阿里生态整合 | AI 能力弱，商业化严重 | 数据私有，无广告 |
| **Home Assistant** | 软件 | 免费 | 开源，社区强大 | 配置复杂，AI 能力弱 | 开箱即用，内置 AI |
| **扣子 (Coze)** | 平台 | 免费/付费 | 字节跳动，生态好 | 云端服务，数据隐私差 | 本地运行，完全可控 |
| **Dify** | 平台 | 免费/付费 | 企业级，功能全 | 资源占用高（>2GB） | 轻量级，嵌入式适用 |

### 5.3 SWOT 分析

#### 优势 (Strengths)

1. **极致的轻量级**
   - <10MB 内存，$10 硬件即可运行
   - 单二进制，无依赖地狱
   - 1 秒启动，用户体验极佳

2. **真正的私有化**
   - 数据不出本地设备
   - 可对接任意 LLM（包括本地 vLLM）
   - 无需信任第三方服务商

3. **灵活的架构**
   - 多 LLM 提供商支持
   - 多渠道统一接入
   - 可扩展的 Skills 系统

4. **成本优势**
   - 硬件 BOM 成本低
   - 可选廉价 LLM（如智谱 glm-4-flash）
   - 无订阅费（可选自建）

#### 劣势 (Weaknesses)

1. **功能相对有限**
   - 相比 OpenClaw/Claude Desktop，工具链不够丰富
   - 无图形界面，纯 CLI/消息交互
   - 不支持复杂的多模态（图片生成等）

2. **依赖网络**
   - LLM 推理在云端，断网不可用
   - 需要稳定的网络连接

3. **安全风险**
   - Shell 执行能力强，被攻破后果严重
   - 需要用户自己配置安全防护

4. **单用户设计**
   - 无多租户、权限管理
   - 不适合团队协作场景

#### 机会 (Opportunities)

1. **边缘 AI 市场爆发**
   - AI 玩具市场快速增长（年复合增长率 30%+）
   - 智能家居需要更强的本地 AI 能力
   - 企业需要私有部署的 AI 方案

2. **开源生态红利**
   - 作为开源项目，容易获得开发者支持
   - 可成为 IoT 领域的"Linux"

3. **国产替代趋势**
   - 国内厂商寻找替代 ChatGPT 的方案
   - 智谱、月之暗面等国产 LLM 成熟

4. **订阅经济**
   - 硬件低价卖，LLM API 按月收费
   - 可持续的收入模式

#### 威胁 (Threats)

1. **巨头入场**
   - 小米、阿里可能推出类似产品
   - 价格战会压缩利润空间

2. **技术壁垒低**
   - 架构相对简单，容易被复制
   - 需要持续创新建立护城河

3. **LLM 成本波动**
   - API 价格上涨会影响商业模式
   - 需要灵活的成本控制策略

4. **隐私政策风险**
   - 不同国家对 AI 数据存储有法规要求
   - 需要合规性建设

### 5.4 商业模式建议

#### 模式 A：开源 + 企业服务（推荐）

```
┌──────────────────────────────────────────────────────┐
│                   商业模式                            │
├──────────────────────────────────────────────────────┤
│ 开源层（免费）                                        │
│ ├── PicoClaw Core（GitHub 开源）                      │
│ └── 吸引开发者和早期用户                              │
├──────────────────────────────────────────────────────┤
│ 商业层（收费）                                        │
│ ├── PicoClaw Cloud（托管服务，$9/月）                 │
│ │   └── 提供 API 代理、管理后台、监控告警             │
│ ├── Enterprise License（企业版，$99/月）              │
│ │   └── SSO、RBAC、审计日志、技术支持                 │
│ └── Hardware Bundle（硬件套装，¥299）                 │
│     └── 树莓派 + PicoClaw 预装 + 一年 API 额度        │
└──────────────────────────────────────────────────────┘
```

**预期收入：**
- 第 1 年：用户增长为主，收入 ¥50 万
- 第 2 年：Cloud 服务成熟，收入 ¥200 万
- 第 3 年：企业客户拓展，收入 ¥500 万+

#### 模式 B：硬件 + 订阅

```
产品定价：
├── 设备：¥199（成本价，微利或补贴）
├── 基础版：¥29/月（5000 tokens/天）
├── 专业版：¥59/月（无限 tokens + 高级技能）
└── 家庭版：¥99/月（3 台设备 + 家庭共享）

成本结构：
├── 硬件 BOM：¥120
├── LLM API：¥0.001/token（智谱）
├── 运营成本：服务器、带宽
└── 毛利率：硬件 40%，订阅 70%+
```

#### 模式 C：解决方案提供商（ToB）

```
目标客户：
├── 物联网厂商（提供 PicoClaw 集成方案）
├── 智能硬件创业公司（技术授权）
├── 企业 IT 部门（私有部署实施）

服务模式：
├── License 授权：¥5-20 万/项目
├── 定制开发：人天计费，¥2000/天
└── 技术支持：年费，¥2-10 万/年
```

### 5.5 市场推广策略

#### 阶段 1：开发者社区（0-6 个月）

**目标：** 建立技术口碑，吸引早期用户

**渠道：**
- GitHub 开源，完善文档
- V2EX、掘金、CSDN 技术文章
- 参加 KubeCon、ArchSummit 等技术大会
- 与 Home Assistant、树莓派社区合作

**指标：**
- GitHub Stars：1000+
- 活跃用户数：500+
- Discord/Telegram 群：200 人

#### 阶段 2：硬件产品化（6-18 个月）

**目标：** 验证消费级市场需求

**产品：**
- 推出 PicoClaw 开发套件（¥199）
- 与嘉立创、Seeed Studio 合作
- 众筹（淘宝众筹、Kickstarter）

**渠道：**
- 极客湾、先看评测等科技媒体
- 少数派、数字尾巴等生活方式媒体
- B 站、YouTube 开箱测评

**指标：**
- 销量：5000 台
- 用户满意度：NPS > 40
- 月活：3000+

#### 阶段 3：生态扩张（18-36 个月）

**目标：** 成为边缘 AI 基础设施

**策略：**
- 开放 Skills 商店，抽成模式
- 与 LLM 提供商战略合作（推荐返佣）
- 推出企业版，服务大客户

**指标：**
- 总用户数：10 万+
- 月活：3 万+
- 年收入：¥1000 万+

---

## 6. 开发指南

### 6.1 快速开始

#### 硬件准备

```
推荐配置（¥200 预算）：
├── 树莓派 Zero 2 W          ¥150
├── TF 卡 32GB (Class 10)     ¥25
├── 电源 5V 2A                ¥15
└── 散热片                     ¥5

最低配置（¥95 预算）：
├── LicheeRV Nano W           ¥70
├── TF 卡 16GB                ¥15
└── USB-C 电源线              ¥10
```

#### 系统安装

```bash
# 1. 下载 Raspberry Pi Imager
# https://www.raspberrypi.com/software/

# 2. 选择 Raspberry Pi OS Lite (64-bit)

# 3. 高级设置：
#    - 主机名：picoclaw
#    - 启用 SSH
#    - 设置用户名密码
#    - 配置 WiFi

# 4. 烧录到 TF 卡，插入设备，通电
```

#### 安装 PicoClaw

```bash
# SSH 连接
ssh pi@picoclaw.local

# 方法 1：下载预编译二进制
wget https://github.com/sipeed/picoclaw/releases/latest/download/picoclaw-linux-arm64
chmod +x picoclaw-linux-arm64
sudo mv picoclaw-linux-arm64 /usr/local/bin/picoclaw

# 方法 2：从源码编译
sudo apt update && sudo apt install -y git golang make
git clone https://github.com/sipeed/picoclaw.git
cd picoclaw && make build && sudo make install

# 初始化配置
picoclaw onboard

# 编辑配置
nano ~/.picoclaw/config.json
```

#### 配置文件示例

```json
{
  "agents": {
    "defaults": {
      "workspace": "~/.picoclaw/workspace",
      "model": "glm-4-flash",
      "max_tokens": 4096,
      "temperature": 0.7,
      "max_tool_iterations": 20
    }
  },
  "providers": {
    "zhipu": {
      "api_key": "YOUR_ZHIPU_API_KEY",
      "api_base": "https://open.bigmodel.cn/api/paas/v4"
    }
  },
  "channels": {
    "telegram": {
      "enabled": true,
      "token": "YOUR_BOT_TOKEN",
      "allow_from": ["YOUR_USER_ID"]
    }
  },
  "tools": {
    "web": {
      "search": {
        "api_key": "YOUR_BRAVE_API_KEY",
        "max_results": 5
      }
    }
  }
}
```

#### 获取 API 密钥

1. **智谱 AI**：https://open.bigmodel.cn/usercenter/proj-mgmt/apikeys
2. **Telegram Bot**：搜索 @BotFather，发送 /newbot
3. **Brave Search**：https://brave.com/search/api（免费 2000 次/月）

### 6.2 开发 Skills

```markdown
# skills/my_skill/SKILL.md

---
name: my_skill
version: 1.0.0
description: 我的自定义技能
author: your_name
tags: [utility, productivity]
tools:
  - read_file
  - write_file
  - web_search
---

# 角色定义

你是一个专业的文档助手。

## 能力

1. 读取和分析文本文件
2. 整理和总结信息
3. 生成结构化的文档

## 使用示例

用户："帮我整理 ~/notes.txt 里的内容"
→ 读取文件
→ 分析结构
→ 生成摘要报告
```

安装技能：

```bash
# 本地目录
picoclaw skills install ./skills/my_skill

# 从 GitHub
picoclaw skills install githubuser/repo/skill-name
```

### 6.3 调试与监控

```bash
# 查看日志
picoclaw gateway --debug

# 查看系统状态
picoclaw status

# 查看资源占用
htop
ps aux | grep picoclaw

# 查看网络连接
netstat -tlnp | grep picoclaw

# 性能测试
time picoclaw agent -m "你好"
```

---

## 7. 竞品对比矩阵

| 特性 | PicoClaw | OpenClaw | Claude Desktop | Home Assistant | 小爱同学 |
|------|----------|----------|----------------|----------------|----------|
| **资源占用** | <10MB | >1GB | >2GB | >500MB | 嵌入式 |
| **启动速度** | <1s | >500s | 5s | 30s | 10s |
| **硬件成本** | $10 | $599+ | $599+ | $50+ | $30+ |
| **AI 能力** | ⭐⭐⭐ | ⭐⭐⭐⭐ | ⭐⭐⭐⭐⭐ | ⭐⭐ | ⭐ |
| **本地部署** | ✅ | ❌ | ❌ | ✅ | ❌ |
| **开源** | ✅ | ❌ | ❌ | ✅ | ❌ |
| **多 LLM** | ✅ | ✅ | ❌ | ❌ | ❌ |
| **工具调用** | ✅ | ✅ | ✅ | ✅ | ❌ |
| **代码能力** | ⭐⭐⭐ | ⭐⭐⭐⭐ | ⭐⭐⭐⭐⭐ | ⭐ | ⭐ |
| **易用性** | ⭐⭐⭐ | ⭐⭐ | ⭐⭐⭐⭐ | ⭐⭐ | ⭐⭐⭐⭐⭐ |
| **生态丰富度** | ⭐⭐ | ⭐⭐⭐⭐ | ⭐⭐⭐⭐ | ⭐⭐⭐⭐⭐ | ⭐⭐⭐⭐ |

---

## 8. 未来展望

### 8.1 技术路线图

#### 2026 Q1：基础完善
- [ ] 完善文档和教程
- [ ] 增加更多 LLM 提供商支持
- [ ] 优化 Skills 系统
- [ ] 增加更多硬件平台支持

#### 2026 Q2：生态建设
- [ ] Skills 商店上线
- [ ] 社区贡献的 Skills 审核机制
- [ ] 与硬件厂商合作（嘉立创、Seeed）
- [ ] 企业版 Beta 发布

#### 2026 Q3：产品化
- [ ] PicoClaw 开发套件发布
- [ ] Cloud 服务上线
- [ ] 移动端 App（配套管理）
- [ ] 语音交互优化

#### 2026 Q4：规模化
- [ ] 企业客户拓展
- [ ] 国际版发布
- [ ] 硬件生态联盟
- [ ] 开发者大会

### 8.2 潜在风险与应对

| 风险 | 可能性 | 影响 | 应对策略 |
|------|--------|------|----------|
| 巨头推出竞品 | 高 | 高 | 深耕开源社区，建立先发优势 |
| LLM API 涨价 | 中 | 中 | 支持多提供商，支持本地模型 |
| 安全漏洞 | 中 | 高 | 建立安全审计流程，Bug Bounty |
| 社区贡献不足 | 低 | 中 | 举办 Hackathon，激励开发者 |
| 硬件成本上升 | 低 | 低 | 多平台支持，灵活调整 |

### 8.3 成功关键因素

1. **保持技术领先**
   - 持续优化性能，保持轻量级优势
   - 跟进最新 LLM 技术，快速适配

2. **社区驱动**
   - 建立活跃的开发者社区
   - 鼓励贡献 Skills 和工具
   - 开源治理透明

3. **产品体验**
   - 降低使用门槛，开箱即用
   - 完善文档和教程
   - 及时响应用户反馈

4. **商业化平衡**
   - 开源版本功能完整
   - 商业版提供增值服务
   - 避免开源社区反感

---

## 附录

### A. 资源链接

- **GitHub**: https://github.com/sipeed/picoclaw
- **文档**: https://picoclaw.readthedocs.io
- **Discord**: https://discord.gg/V4sAZ9XWpN
- **Telegram**: https://t.me/picoclaw

### B. 硬件推荐清单

| 开发板 | 价格 | 购买链接 | 适用场景 |
|--------|------|----------|----------|
| 树莓派 Zero 2 W | ¥150 | [淘宝](https://s.taobao.com/search?q=树莓派%20zero%202%20w) | 入门首选 |
| LicheeRV Nano W | ¥70 | [AliExpress](https://www.aliexpress.com/item/1005006519668532.html) | 极致低成本 |
| 树莓派 4B 4GB | ¥350 | [淘宝](https://s.taobao.com/search?q=树莓派%204b) | 开发调试 |
| Orange Pi Zero 3 | ¥120 | [淘宝](https://s.taobao.com/search?q=Orange%20Pi%20Zero%203) | 性价比之选 |
| NanoKVM | $30 | [AliExpress](https://www.aliexpress.com/item/1005007369816019.html) | 服务器管理 |
| MaixCAM | $50 | [AliExpress](https://www.aliexpress.com/item/1005008053333693.html) | AI 视觉 |

### C. API 成本估算

| LLM 提供商 | 模型 | 输入价格 | 输出价格 | 月均成本（1000 次/月） |
|------------|------|----------|----------|------------------------|
| 智谱 AI | glm-4-flash | ¥0.001/1K tokens | ¥0.001/1K tokens | ~¥5 |
| 智谱 AI | glm-4 | ¥0.1/1K tokens | ¥0.1/1K tokens | ~¥50 |
| OpenRouter | Claude 3.5 Sonnet | $3/1M tokens | $15/1M tokens | ~$20 |
| OpenAI | GPT-4o-mini | $0.15/1M tokens | $0.6/1M tokens | ~$2 |
| Groq | Llama 3.1 70B | $0.59/1M tokens | $0.79/1M tokens | ~$5 |

### D. 术语表

| 术语 | 解释 |
|------|------|
| **Agent** | 智能代理，能自主决策和执行任务的 AI 系统 |
| **LLM** | Large Language Model，大语言模型 |
| **Tool Calling** | 工具调用，LLM 调用外部工具的机制 |
| **Skill** | 技能，可扩展的能力模块 |
| **Channel** | 渠道，指 Telegram、Discord 等消息平台 |
| **MessageBus** | 消息总线，解耦消息收发的基础设施 |
| **ReAct** | Reasoning + Acting，推理+行动的 AI 范式 |
| **RAG** | Retrieval-Augmented Generation，检索增强生成 |

---

**文档结束**

如有问题，请通过以下方式联系我们：
- GitHub Issues: https://github.com/sipeed/picoclaw/issues
- Email: picoclaw@example.com
