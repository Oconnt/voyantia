package skills

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestSkillsMPSearchAndPreview(t *testing.T) {
	market := NewSkillsMP("test-market-key")
	const source = "https://github.com/example/observability/tree/main/skills/triage"
	const raw = "---\nname: triage\ndescription: Investigate a service\n---\nRead evidence."
	market.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		var body string
		switch r.URL.Host {
		case "skillsmp.com":
			if r.URL.Path != "/api/v1/skills/search" || r.URL.Query().Get("q") != "logs & metrics" || r.URL.Query().Get("page") != "2" || r.Header.Get("Authorization") != "Bearer test-market-key" {
				t.Fatal("incorrect marketplace request")
			}
			body = `{"success":true,"data":{"skills":[{"name":"triage","githubUrl":"` + source + `","skillUrl":"https://unrelated.example/triage"}],"pagination":{"page":2,"hasNext":true}}}`
		case "raw.githubusercontent.com":
			if r.Header.Get("Authorization") != "" || r.URL.Path != "/example/observability/main/skills/triage/SKILL.md" {
				t.Fatal("unexpected preview destination or credentials")
			}
			body = raw
		default:
			t.Fatalf("unexpected destination %s", r.URL.Host)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})
	got, err := market.Search(t.Context(), "logs & metrics", 2)
	if err != nil || len(got.Skills) != 1 || !got.Pagination.HasNext || got.Skills[0].SkillURL != "" {
		t.Fatal(got, err)
	}
	content, doc, err := market.Preview(t.Context(), got.Skills[0].GitHubURL)
	if err != nil || doc.Name != "triage" || content != raw {
		t.Fatal(doc, err)
	}
}

func TestSkillsMPReadLimits(t *testing.T) {
	market := NewSkillsMP("")
	market.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") != "" {
			t.Fatal("unexpected anonymous credential")
		}
		status, body := http.StatusTooManyRequests, ""
		if r.URL.Host == "raw.githubusercontent.com" {
			status, body = 200, strings.Repeat("x", 16385)
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	if _, err := market.Search(t.Context(), "loki", 1); !errors.Is(err, ErrMarketQuota) {
		t.Fatal(err)
	}
	if _, err := market.Search(t.Context(), "*", 1); !errors.Is(err, ErrMarketQuery) {
		t.Fatal(err)
	}
	if _, _, err := market.Preview(t.Context(), "https://github.com/example/skill"); !errors.Is(err, ErrMarketDocument) {
		t.Fatal(err)
	}
	for _, source := range []string{"https://example.com/org/repo", "https://github.com@127.0.0.1/org/repo", "https://github.com/org/repo/tree/main/%2e%2e", "https://github.com/org/repo/blob/main/run.sh"} {
		if _, err := rawDocumentURL(source); !errors.Is(err, ErrMarketSource) {
			t.Fatalf("unexpected accepted source %q", source)
		}
	}
}
