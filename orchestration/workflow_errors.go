package orchestration

import (
	"errors"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/model/openaimodel"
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

func workflowCallFailure(err error) error {
	if e, ok := errors.AsType[*workflowFailure](err); ok {
		return e
	}
	msg := "Agent 执行失败，未取得可分类的错误信息"
	reason := provider.CallFailureReason(err)
	switch {
	case reason != "":
		msg = reason
	case errors.Is(err, errNoModelText):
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
