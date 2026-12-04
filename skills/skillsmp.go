package skills

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

type MarketSkill struct {
	Name        string `json:"name"`
	Author      string `json:"author"`
	Description string `json:"description"`
	Stars       int    `json:"stars"`
	GitHubURL   string `json:"githubUrl"`
	SkillURL    string `json:"skillUrl"`
}

type MarketResults struct {
	Skills     []MarketSkill `json:"skills"`
	Pagination struct {
		Page    int  `json:"page"`
		HasNext bool `json:"hasNext"`
	} `json:"pagination"`
}

type SkillsMP struct {
	key    string
	client *http.Client
}

func NewSkillsMP(apiKey string) *SkillsMP {
	return &SkillsMP{key: apiKey, client: &http.Client{
		Timeout:       12 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

var (
	ErrMarketQuery    = errors.New("请输入含字母或数字的关键词（最多 120 个字符）和有效页码")
	ErrMarketSource   = errors.New("请选择 GitHub 仓库中的 SKILL.md")
	ErrMarketQuota    = errors.New("SkillsMP 搜索额度已用尽，请稍后重试或查看官网")
	ErrMarketDocument = errors.New("此技能不符合单文件 SKILL.md 的导入要求")
)

func publicURL(raw, host string) (*url.URL, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host != host || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, false
	}
	return u, true
}

func (m *SkillsMP) fetch(ctx context.Context, endpoint, token, accept string, limit int64) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Accept", accept)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := m.client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, resp.StatusCode, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	return body, resp.StatusCode, err
}

func (m *SkillsMP) Search(ctx context.Context, query string, page int) (MarketResults, error) {
	var reply struct {
		Success bool          `json:"success"`
		Data    MarketResults `json:"data"`
	}
	query = strings.TrimSpace(query)
	if page < 1 || utf8.RuneCountInString(query) > 120 || strings.IndexFunc(query, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) }) < 0 {
		return MarketResults{}, ErrMarketQuery
	}
	params := url.Values{"q": {query}, "page": {strconv.Itoa(page)}, "limit": {"12"}, "sortBy": {"stars"}}
	body, status, err := m.fetch(ctx, "https://skillsmp.com/api/v1/skills/search?"+params.Encode(), m.key, "application/json", 1<<20)
	switch status {
	case http.StatusTooManyRequests:
		return MarketResults{}, ErrMarketQuota
	case http.StatusUnauthorized:
		return MarketResults{}, errors.New("SkillsMP 鉴权失败，请检查服务端 SKILLSMP_API_KEY")
	}
	if err != nil || len(body) > 1<<20 || json.Unmarshal(body, &reply) != nil || !reply.Success || reply.Data.Skills == nil || reply.Data.Pagination.Page != page {
		return MarketResults{}, errors.New("暂时无法获取 SkillsMP 搜索结果，请重试或打开官网")
	}
	for i := range reply.Data.Skills {
		item := &reply.Data.Skills[i]
		if _, ok := publicURL(item.SkillURL, "skillsmp.com"); !ok {
			item.SkillURL = ""
		}
		if _, ok := publicURL(item.GitHubURL, "github.com"); !ok {
			item.GitHubURL = ""
		}
	}
	return reply.Data, nil
}

// SkillsMP links to a GitHub tree, file, or repository. Fetch only its public
// SKILL.md on the fixed raw-content host, without forwarding marketplace credentials.
func rawDocumentURL(source string) (string, error) {
	u, ok := publicURL(source, "github.com")
	if !ok {
		return "", ErrMarketSource
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) < 2 {
		return "", ErrMarketSource
	}
	for _, p := range parts {
		if p == "" || p == "." || p == ".." || strings.ContainsRune(p, '\\') || strings.IndexFunc(p, unicode.IsControl) >= 0 {
			return "", ErrMarketSource
		}
	}
	path := append([]string{}, parts[:2]...)
	switch {
	case len(parts) == 2:
		path = append(path, "HEAD", "SKILL.md")
	case len(parts) >= 4 && parts[2] == "tree":
		path = append(path, parts[3:]...)
		path = append(path, "SKILL.md")
	case len(parts) >= 5 && parts[2] == "blob" && parts[len(parts)-1] == "SKILL.md":
		path = append(path, parts[3:]...)
	default:
		return "", ErrMarketSource
	}
	return (&url.URL{Scheme: "https", Host: "raw.githubusercontent.com", Path: "/" + strings.Join(path, "/")}).String(), nil
}

func (m *SkillsMP) Preview(ctx context.Context, source string) (string, Document, error) {
	endpoint, err := rawDocumentURL(source)
	if err != nil {
		return "", Document{}, err
	}
	body, _, err := m.fetch(ctx, endpoint, "", "text/plain", 16384)
	if err != nil {
		return "", Document{}, errors.New("无法从 GitHub 读取 SKILL.md，请查看来源仓库")
	}
	doc, err := ParseDocument(string(body))
	if err != nil {
		return "", Document{}, fmt.Errorf("%w：%s", ErrMarketDocument, err)
	}
	return string(body), doc, nil
}
