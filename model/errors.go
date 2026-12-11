package model

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"

	anthropic "github.com/anthropics/anthropic-sdk-go"
	openai "github.com/openai/openai-go/v3"
	"google.golang.org/adk/v2/model/anthropicmodel"
	"google.golang.org/adk/v2/model/openaimodel"
	"google.golang.org/genai"
)

func providerHTTPError(err error) (int, string) {
	if e, ok := errors.AsType[*openai.Error](err); ok {
		return e.StatusCode, e.Message
	}
	if e, ok := errors.AsType[*anthropicmodel.APIError](err); ok {
		return e.StatusCode, e.Message
	}
	if e, ok := errors.AsType[*anthropic.Error](err); ok {
		return e.StatusCode, ""
	}
	if e, ok := errors.AsType[genai.APIError](err); ok {
		return e.Code, e.Message
	}
	if e, ok := errors.AsType[*genai.APIError](err); ok {
		return e.Code, e.Message
	}
	return 0, ""
}

// CallFailureReason returns a safe description for Dashboard users. Never include
// the raw SDK error, which can contain credentials, requests or provider output.
func CallFailureReason(err error) string {
	status, detail := providerHTTPError(err)
	var netErr net.Error
	var requestErr *url.Error
	switch {
	case status >= 400 && status <= 599:
		reason := "请求被拒绝"
		switch status {
		case 400, 422:
			reason = "请求参数被拒绝，请核对模型 ID 与接口协议"
		case 402:
			reason = "余额或计费额度不足"
		case 401, 403:
			reason = "鉴权或模型访问权限不足"
		case 404:
			reason = "模型或服务地址不存在"
		case 429:
			reason = "请求受限，请检查厂商限流与配额"
			if strings.Contains(detail, "(2056)") && strings.Contains(strings.ToLower(detail), "token plan") {
				reason = "MiniMax Token Plan 用量已达上限，错误码 2056。请在 MiniMax 控制台查看可用额度，额度恢复后再试"
			}
		case 408, 504:
			reason = "上游请求超时"
		default:
			if status >= 500 {
				reason = "上游服务异常"
			}
		}
		return fmt.Sprintf("模型服务返回 HTTP %d（%s）", status, reason)
	case errors.Is(err, context.DeadlineExceeded):
		return "调用超时"
	case errors.Is(err, context.Canceled):
		return "调用已取消"
	case errors.As(err, &netErr) && netErr.Timeout():
		return "访问上游服务时网络超时"
	case errors.As(err, &requestErr), errors.As(err, &netErr):
		return "无法完成与上游服务的网络连接"
	case errors.Is(err, openaimodel.ErrNoChoices), errors.Is(err, openaimodel.ErrNoOutputItems):
		return "模型响应中没有候选结果"
	case errors.Is(err, ErrCompletionTokenLimit):
		return "模型生成正文前已耗尽输出预算（MAX_TOKENS，含推理 token）"
	case errors.Is(err, openaimodel.ErrNoTextOrToolContent), errors.Is(err, openaimodel.ErrEmptyResponse):
		return "模型结束了本轮调用，但没有返回可用正文"
	}
	return ""
}
