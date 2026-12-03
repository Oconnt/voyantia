package closedloop

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"voyantia/orchestration"
	"voyantia/state"
)

type Report struct {
	Diagnosis     *orchestration.Report `json:"diagnosis,omitempty"`
	Evidence      json.RawMessage       `json:"evidence,omitempty"`
	ActionReceipt *state.ActionReceipt  `json:"action_receipt,omitempty"`
	Version       int                   `json:"version"`
	Outcome       string                `json:"outcome"`
	Summary       string                `json:"summary"`
	Reply         string                `json:"reply,omitempty"`
	References    []string              `json:"evidence_ids,omitempty"`
	Gaps          []string              `json:"gaps,omitempty"`
	Plan          *Plan                 `json:"plan,omitempty"`
	Approval      *state.Approval       `json:"approval,omitempty"`
	Action        string                `json:"action,omitempty"`
	Verification  []state.Observation   `json:"verification,omitempty"`
	Digest        string                `json:"evidence_checkpoint,omitempty"`
	Markdown      string                `json:"markdown"`
}

func buildReport(t state.Task) (Report, error) {
	var cp Checkpoint
	if len(t.Checkpoint) > 0 && (Digest(t.Checkpoint) != t.Digest || json.Unmarshal(t.Checkpoint, &cp) != nil) {
		return Report{}, errors.New("checkpoint integrity check failed")
	}
	r := Report{Evidence: t.Evidence, Diagnosis: cp.Diagnosis, ActionReceipt: t.ActionReceipt, Version: 1, Outcome: t.Outcome, Summary: cp.Assessment, References: cp.References, Gaps: cp.Evidence.Gaps, Plan: cp.Plan, Approval: t.Approval, Action: t.Action, Verification: t.Verification, Digest: t.Digest}
	if r.Outcome == "" {
		r.Outcome = "仅完成诊断"
	}
	if r.Summary == "" {
		r.Summary = r.Outcome
	}
	r.Reply = r.Summary
	var b strings.Builder
	fmt.Fprintf(&b, "# 事故 %s\n\n%s\n\n%s\n", t.ID, r.Outcome, r.Summary)
	if d := r.Diagnosis; d != nil {
		fmt.Fprintf(&b, "\n## 影响\n\n%s\n\n## 事实与证据\n", d.Impact)
		for _, f := range d.Facts {
			fmt.Fprintf(&b, "\n- %s（%s）", f.Text, strings.Join(f.EvidenceIDs, "、"))
		}
		b.WriteString("\n")
		if len(d.Hypotheses) > 0 {
			fmt.Fprintf(&b, "\n## 待验证的解释\n\n- %s\n", strings.Join(d.Hypotheses, "\n- "))
		}
		if len(d.Actions) > 0 {
			fmt.Fprintf(&b, "\n## 后续事项\n\n- %s\n", strings.Join(d.Actions, "\n- "))
		}
	}
	if len(r.References) > 0 {
		fmt.Fprintf(&b, "\n证据引用　%s\n", strings.Join(r.References, "、"))
	}
	if len(r.Gaps) > 0 {
		fmt.Fprintf(&b, "\n数据缺口　%s\n", strings.Join(r.Gaps, "、"))
	}
	if r.Approval != nil {
		fmt.Fprintf(&b, "\n审批　%s（%s）\n", r.Approval.Decision, r.Approval.Actor)
	}
	if r.Action != "" {
		fmt.Fprintf(&b, "\n处置记录　%s\n", r.Action)
	}
	if len(r.Verification) > 0 {
		rows, _ := json.MarshalIndent(r.Verification, "", "  ")
		fmt.Fprintf(&b, "\n## 复检记录\n\n```json\n%s\n```\n", rows)
	}
	r.Markdown = b.String()
	return r, nil
}
