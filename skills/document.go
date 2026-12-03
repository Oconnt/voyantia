package skills

import (
	_ "embed"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

//go:embed library/change-correlation/SKILL.md
var ChangeCorrelation string

type Document struct {
	Name        string `json:"name" yaml:"name"`
	Description string `json:"description" yaml:"description"`
}

var documentName = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

func ParseDocument(raw string) (Document, error) {
	var doc Document
	if len(raw) > 16384 || !utf8.ValidString(raw) {
		return doc, fmt.Errorf("SKILL.md 需要使用 UTF-8，最大 16 KiB")
	}
	text := strings.TrimPrefix(strings.ReplaceAll(raw, "\r\n", "\n"), "\ufeff")
	header, ok := strings.CutPrefix(text, "---\n")
	if !ok {
		return doc, fmt.Errorf("文件开头需要用 --- 包围的 YAML 信息")
	}
	meta, body, ok := strings.Cut(header, "\n---\n")
	if !ok || strings.TrimSpace(body) == "" {
		return doc, fmt.Errorf("请在 YAML 结束标记 --- 后填写 Markdown 操作说明")
	}
	if err := yaml.Unmarshal([]byte(meta), &doc); err != nil {
		return doc, fmt.Errorf("技能 YAML 格式无效")
	}
	if !documentName.MatchString(doc.Name) || len(doc.Name) > 64 {
		return doc, fmt.Errorf("name 应为 1 至 64 位小写字母、数字，可用单个连字符分隔")
	}
	if strings.TrimSpace(doc.Description) == "" || utf8.RuneCountInString(doc.Description) > 1024 {
		return doc, fmt.Errorf("description 需要填写适用场景，最多 1024 个字符")
	}
	return doc, nil
}
