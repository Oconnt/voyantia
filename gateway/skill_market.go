package gateway

import (
	"errors"
	"net/http"
	"strconv"

	"voyantia/skills"
)

func marketSearch(m *skills.SkillsMP) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		page := 1
		if q.Has("page") {
			page, _ = strconv.Atoi(q.Get("page"))
		}
		result, err := m.Search(r.Context(), q.Get("q"), page)
		if err != nil {
			status := http.StatusBadGateway
			switch {
			case errors.Is(err, skills.ErrMarketQuery):
				status = http.StatusBadRequest
			case errors.Is(err, skills.ErrMarketQuota):
				status = http.StatusTooManyRequests
			}
			writeError(w, status, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, result)
	}
}

func marketPreview(m *skills.SkillsMP) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		raw, doc, err := m.Preview(r.Context(), r.URL.Query().Get("source"))
		if err != nil {
			status := http.StatusBadGateway
			if errors.Is(err, skills.ErrMarketSource) || errors.Is(err, skills.ErrMarketDocument) {
				status = http.StatusBadRequest
			}
			writeError(w, status, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"name": doc.Name, "document": raw})
	}
}
