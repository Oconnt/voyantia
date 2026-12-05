package workflow

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"unicode/utf8"
)

type NodeKind string

const (
	Start    NodeKind = "start"
	Agent    NodeKind = "agent"
	End      NodeKind = "end"
	Branch   NodeKind = "branch"
	Feedback NodeKind = "loop"
)

type Position struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
}

func (p *Position) UnmarshalJSON(raw []byte) error {
	var point struct {
		X *float64 `json:"x"`
		Y *float64 `json:"y"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&point); err != nil {
		return err
	}
	if point.X == nil || point.Y == nil {
		return errors.New("节点坐标需要 x 和 y")
	}
	p.X, p.Y = *point.X, *point.Y
	return nil
}

func (n Node) UsesAgent() bool { return n.Type == "" || n.Type == Agent || n.Type == Feedback }

func (n Node) canMergeInput(field string) bool {
	if n.Type != Agent && n.Type != Feedback {
		return false
	}
	switch n.Inputs.kind(field) {
	case String, Array, Strings:
		return true
	}
	return false
}

func (n Node) validate(version int) error {
	if strings.TrimSpace(n.Name) == "" || utf8.RuneCountInString(n.Name) > 80 {
		return errors.New("节点名称须为 1 至 80 字")
	}
	if version == 2 && (n.Position == nil || n.Type == "") {
		return fmt.Errorf("节点 %s 缺少类型或坐标", n.Name)
	}
	if p := n.Position; p != nil && (math.Abs(p.X) > 1e7 || math.Abs(p.Y) > 1e7 || math.IsNaN(p.X) || math.IsNaN(p.Y)) {
		return errors.New("节点坐标无效")
	}
	if n.UsesAgent() {
		if n.Loop != nil {
			switch n.Loop.Mode {
			case "fixed":
				return n.validateFixedLoop(version)
			case "", "until":
				if n.Loop.Members != nil {
					return errors.New("按条件复检只使用节点的执行目标")
				}
				if n.Loop.RecordField != nil || n.Loop.OutputMember != "" {
					return errors.New("记录字段和输出整理成员仅适用于固定轮数循环")
				}
			default:
				return errors.New("未知循环模式")
			}
		}
		if strings.TrimSpace(n.Role) == "" || len(n.Role) > 4096 || (n.Agent == "") == (n.Peer == "") {
			return fmt.Errorf("节点 %s 需要角色和唯一执行目标", n.Name)
		}
		if !n.Inputs.valid() || !n.Outputs.valid() {
			return fmt.Errorf("节点 %s 的输入和输出各需 1 至 8 个不同名的有效字段", n.Name)
		}
		if n.Type == Feedback && n.Loop == nil {
			return errors.New("循环节点需要结束条件")
		}
		if n.Loop != nil && (n.Loop.MaxRounds < 2 || n.Loop.MaxRounds > 8 || n.Outputs.kind(n.Loop.Until) != Boolean) {
			return fmt.Errorf("节点 %s 的复检需要布尔输出和 2 至 8 轮上限", n.Name)
		}
		return nil
	}
	if version != 2 || n.Agent != "" || n.Peer != "" || n.Loop != nil {
		return errors.New("控制节点的配置无效")
	}
	switch n.Type {
	case Start:
		if n.ID != InputNode || len(n.Inputs) != 0 || !n.Outputs.valid() {
			return errors.New("开始节点需要有效的输出签名")
		}
	case End:
		if !n.Inputs.valid() || len(n.Outputs) != 0 {
			return errors.New("结束节点需要输入字段且不能作为发送节点")
		}
	case Branch:
		t := n.Inputs.kind("value")
		if !n.Inputs.valid() || len(n.Inputs) != 2 || n.Inputs.kind("condition") != Boolean || t == "" || !slices.Equal(n.Outputs, Signature{{"yes", t}, {"no", t}}) {
			return errors.New("条件分支需要 condition、value 输入及同类型的 yes、no 输出")
		}
	default:
		return errors.New("未知节点类型")
	}
	return nil
}

type Transform string

const (
	Identity Transform = "identity"
	Trim     Transform = "trim"
	ToJSON   Transform = "stringify"
	FromJSON Transform = "parse"
)

func (t Transform) accepts(src, dst Kind) bool {
	if src == "" || dst == "" {
		return false
	}
	switch t {
	case "", Identity:
		return src == dst
	case Trim:
		return src == String && dst == String
	case ToJSON:
		return src != String && dst == String
	case FromJSON:
		return src == String && dst != String
	default:
		return false
	}
}

// apply 只执行枚举中的转换。parse 的结果仍须通过目标端口的类型校验。
func (t Transform) apply(raw json.RawMessage, dst Kind) (json.RawMessage, error) {
	switch t {
	case "", Identity:
		return raw, nil
	case ToJSON:
		return json.Marshal(string(raw))
	case Trim, FromJSON:
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, err
		}
		if t == Trim {
			return json.Marshal(strings.TrimSpace(s))
		}
		out := json.RawMessage(bytes.TrimSpace([]byte(s)))
		if json.Valid(out) && dst.matches(out) {
			return out, nil
		}
	}
	return nil, errors.New("字段转换结果不符合目标类型")
}
