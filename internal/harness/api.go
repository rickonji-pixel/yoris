package harness

import (
	"e.coding.net/xverse-git/rickon-self/yoris/internal/approval"
	mcpclient "e.coding.net/xverse-git/rickon-self/yoris/internal/mcp"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/sandbox"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/tool"
)

type Tool = tool.Tool
type ToolSchema = tool.ToolSchema
type Schema = tool.Schema
type Property = tool.Property
type Manifest = tool.Manifest
type Plugin = tool.Plugin
type Invocation = tool.Invocation
type Response = tool.Response
type ToolError = tool.ToolError
type Effect = tool.Effect
type Action = approval.Action
type Decision = approval.Decision
type ApprovalRequest = approval.ApprovalRequest
type ApprovalContext = approval.ApprovalContext
type ReviewInput = approval.ReviewInput
type ReviewFunc = approval.ReviewFunc
type ApprovalMode = tool.ApprovalMode
type Executor = sandbox.Server
type ExecutorConfig = sandbox.Config

const EffectRead = tool.EffectRead
const EffectWrite = tool.EffectWrite
const EffectDestructive = tool.EffectDestructive
const EffectUnknown = tool.EffectUnknown
const ApprovalAuto = tool.ApprovalAuto
const ApprovalReview = tool.ApprovalReview
const Allow = approval.Allow
const Ask = approval.Ask
const Deny = approval.Deny

func DecodeStrict(b []byte, dst any) error            { return tool.DecodeStrict(b, dst) }
func Failure(id, code, message string) Response       { return tool.Failure(id, code, message) }
func ReviewerFromEnv() ReviewFunc                     { return approval.ReviewerFromEnv() }
func NewExecutor(c ExecutorConfig) (*Executor, error) { return sandbox.NewServer(c) }

func ModelToolName(plugin, name string) string { return mcpclient.ModelToolName(plugin, name) }
