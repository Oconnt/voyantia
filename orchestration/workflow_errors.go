package orchestration

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"

	anthropic "github.com/anthropics/anthropic-sdk-go"
	openai "github.com/openai/openai-go/v3"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/model/openaimodel"
	"google.golang.org/genai"
	provider "voyantia/model"
)

// Only the description crosses the Dashboard boundary. SDK error strings can
// contain a request URL, provider response body or excerpts of the input.
type workflowFailure struct {
	description string
	cause       error
}

func (e *workflowFailure) Error() string { return e.description }
func (e *workflowFailure) Unwrap() error { return e.cause }

func providerHTTPStatus(err error) int {
	if e, ok := errors.AsType[*openai.Error](err); ok {
		return e.StatusCode
	}
	if e, ok := errors.AsType[*anthropic.Error](err); ok {
		return e.StatusCode
	}
	if e, ok := errors.AsType[genai.APIError](err); ok {
		return e.Code
	}
	if e, ok := errors.AsType[*genai.APIError](err); ok {
		return e.Code
	}
	return 0
}

func workflowCallFailure(err error) error {
	if e, ok := errors.AsType[*workflowFailure](err); ok {
		return e
	}
	msg := "Agent 执行失败，未取得可分类的错误信息"
	status := providerHTTPStatus(err)
	var netErr net.Error
	var requestErr *url.Error
	switch {
	case status >= 400 && status <= 599:
		reason := "请求被拒绝"
		switch status {
		case 401, 403:
			reason = "鉴权或模型访问权限不足"
		case 404:
			reason = "模型或服务地址不存在"
		case 429:
			reason = "请求受限，请检查厂商限流与配额"
		case 408, 504:
			reason = "上游请求超时"
		default:
			if status >= 500 {
				reason = "上游服务异常"
			}
		}
		msg = fmt.Sprintf("模型服务返回 HTTP %d（%s）", status, reason)
	case errors.Is(err, context.DeadlineExceeded):
		msg = "调用模型或工具超时"
	case errors.Is(err, context.Canceled):
		msg = "调用已取消"
	case errors.As(err, &netErr) && netErr.Timeout():
		msg = "访问上游服务时网络超时"
	case errors.As(err, &requestErr):
		msg = "无法完成与上游服务的网络连接"
	case errors.Is(err, openaimodel.ErrNoChoices), errors.Is(err, openaimodel.ErrNoOutputItems):
		msg = "模型响应中没有候选结果"
	case errors.Is(err, provider.ErrCompletionTokenLimit):
		msg = "模型生成正文前已耗尽输出预算（MAX_TOKENS，含推理 token）"
	case errors.Is(err, errNoModelText), errors.Is(err, openaimodel.ErrNoTextOrToolContent), errors.Is(err, openaimodel.ErrEmptyResponse):
		msg = "模型结束了本轮调用，但没有返回可用正文"
	case errors.Is(err, agent.ErrLLMCallsLimitExceeded):
		msg = "节点达到模型调用次数上限"
	case errors.Is(err, openaimodel.ErrFunctionCallArgs), errors.Is(err, openaimodel.ErrFunctionCallMissingName):
		msg = "模型返回了无效的工具调用"
	}
	return &workflowFailure{msg, err}
}

// Check the final model event before ADK discards the provider finish reason.
// In particular, partial JSON at a token limit is not a valid text-port value.
func checkWorkflowReply(_ agent.Context, resp *model.LLMResponse, _ error) (*model.LLMResponse, error) {
	if resp == nil || resp.Partial {
		return nil, nil
	}
	code := string(resp.FinishReason)
	if resp.ErrorCode != "" {
		code = resp.ErrorCode
	}
	var msg string
	switch code {
	case "MAX_TOKENS":
		msg = "模型输出达到 token 上限（MAX_TOKENS），未完整返回"
	case "SAFETY", "BLOCKLIST", "PROHIBITED_CONTENT", "MODEL_ARMOR", "JAILBREAK", "RECITATION":
		msg = "模型服务拦截了本次回复（" + code + "）"
	case "MALFORMED_FUNCTION_CALL", "UNEXPECTED_TOOL_CALL":
		msg = "模型返回了无效的工具调用（" + code + "）"
	default:
		if resp.ErrorCode == "" {
			return nil, nil
		}
		msg = "模型服务返回了错误事件"
	}
	return nil, &workflowFailure{description: msg}
}
