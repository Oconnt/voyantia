// Package workflow 编译带字段签名的 Agent 拓扑。
package workflow

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"unicode/utf8"
)

const InputNode = "$input"
const maxOutput = 32 << 10

var identifier = regexp.MustCompile("^[a-zA-Z][a-zA-Z0-9_]{0,47}$")

type Kind string

const (
	String  Kind = "string"
	Number  Kind = "number"
	Boolean Kind = "boolean"
	Strings Kind = "string[]"
	Object  Kind = "object"
	Array   Kind = "array"
)

type Field struct {
	Name string `json:"name"`
	Type Kind   `json:"type"`
}
type Signature []Field

type Loop struct {
	Mode         string       `json:"mode,omitempty"`
	Until        string       `json:"until,omitempty"`
	MaxRounds    int          `json:"max_rounds"`
	Members      []LoopMember `json:"members,omitempty"`
	RecordField  *string      `json:"record_field,omitempty"`
	OutputMember string       `json:"output_member,omitempty"`
}
type LoopMember struct {
	Name  string `json:"name"`
	Agent string `json:"agent,omitempty"`
	Peer  string `json:"peer,omitempty"`
	Role  string `json:"role"`
}
type Node struct {
	Type     NodeKind  `json:"type,omitempty"`
	Position *Position `json:"position,omitempty"`
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	Agent    string    `json:"agent,omitempty"`
	Peer     string    `json:"peer,omitempty"`
	Role     string    `json:"role"`
	Inputs   Signature `json:"inputs"`
	Outputs  Signature `json:"outputs"`
	Loop     *Loop     `json:"loop,omitempty"`
}
type Edge struct {
	From      string    `json:"from"`
	Output    string    `json:"output"`
	To        string    `json:"to"`
	Input     string    `json:"input"`
	Transform Transform `json:"transform,omitempty"`
}
type Definition struct {
	Version     int    `json:"version,omitempty"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Nodes       []Node `json:"nodes"`
	Edges       []Edge `json:"edges"`
}

func (s Signature) kind(name string) Kind {
	for _, f := range s {
		if f.Name == name {
			return f.Type
		}
	}
	return ""
}
func (s Signature) valid() bool {
	if len(s) < 1 || len(s) > 8 {
		return false
	}
	seen := map[string]bool{}
	for _, f := range s {
		if !identifier.MatchString(f.Name) || seen[f.Name] {
			return false
		}
		switch f.Type {
		case String, Number, Boolean, Strings, Object, Array:
		default:
			return false
		}
		seen[f.Name] = true
	}
	return true
}

// Plan 在编译后只读。多个独立运行可共享同一个计划。
type Plan struct {
	start         Signature
	explicitStart bool
	nodes         map[string]Node
	incoming      map[string][]Edge
	next          map[string][]string
	dependencies  map[string]int
	roots         []string
}

func Compile(d Definition) (*Plan, error) {
	if strings.TrimSpace(d.Name) == "" || utf8.RuneCountInString(d.Name) > 80 || utf8.RuneCountInString(d.Description) > 500 {
		return nil, errors.New("请填写工作流名称（最多 80 字），说明最多 500 字")
	}
	if d.Version != 0 && d.Version != 1 && d.Version != 2 {
		return nil, errors.New("不支持的工作流 DSL 版本")
	}
	maxNodes := 32
	if d.Version == 2 {
		maxNodes++
	}
	if len(d.Nodes) < 1 || len(d.Nodes) > maxNodes || len(d.Edges) > 256 {
		return nil, errors.New("工作流最多支持 32 个业务节点和 256 条连接")
	}
	p := &Plan{start: Signature{{"text", String}}, nodes: map[string]Node{}, incoming: map[string][]Edge{}, next: map[string][]string{}, dependencies: map[string]int{}}
	for _, n := range d.Nodes {
		if err := n.validate(d.Version); err != nil {
			return nil, err
		}
		if n.Type == Start {
			if p.explicitStart {
				return nil, errors.New("一个工作流只能有一个开始节点")
			}
			p.explicitStart = true
			p.start = n.Outputs
			continue
		}
		if !identifier.MatchString(n.ID) || p.nodes[n.ID].ID != "" {
			return nil, errors.New("节点标识无效或重复")
		}
		p.nodes[n.ID] = n
	}
	if len(p.nodes) == 0 || (d.Version == 2 && !p.explicitStart) {
		return nil, errors.New("请添加开始节点和至少一个业务节点")
	}
	type port struct{ node, field string }
	bound := map[port]Edge{}
	type binding struct{ source, target port }
	seen := map[binding]bool{}
	for _, e := range d.Edges {
		target := p.nodes[e.To]
		src := p.nodes[e.From].Outputs
		if e.From == InputNode {
			src = p.start
		}
		kind := src.kind(e.Output)
		if !e.Transform.accepts(kind, target.Inputs.kind(e.Input)) {
			return nil, errors.New("连接的字段不存在或两端类型不同")
		}
		key := port{e.To, e.Input}
		link := binding{port{e.From, e.Output}, key}
		if seen[link] {
			return nil, fmt.Errorf("输入 %s.%s 已连接这个输出", target.Name, e.Input)
		}
		seen[link] = true
		if prior, occupied := bound[key]; occupied {
			// A branch emits exactly one of its two ports. Its complementary
			// outputs can therefore share one terminal field of any type.
			alternative := target.Type == End && p.nodes[e.From].Type == Branch &&
				prior.From == e.From && prior.Output != e.Output
			if d.Version != 2 || !(target.canMergeInput(e.Input) || alternative) {
				return nil, fmt.Errorf("输入 %s.%s 不能组合这些来源", target.Name, e.Input)
			}
		}
		bound[key] = e
		p.incoming[e.To] = append(p.incoming[e.To], e)
		if e.From != InputNode {
			p.dependencies[e.To]++
			p.next[e.From] = append(p.next[e.From], e.To)
		}
	}
	pending := map[string]int{}
	for _, n := range d.Nodes {
		if n.Type == Start {
			continue
		}
		for _, f := range n.Inputs {
			if _, ok := bound[port{n.ID, f.Name}]; !ok {
				return nil, fmt.Errorf("请连接输入 %s.%s", n.Name, f.Name)
			}
		}
		pending[n.ID] = p.dependencies[n.ID]
		if pending[n.ID] == 0 {
			p.roots = append(p.roots, n.ID)
		}
	}
	queue := append([]string(nil), p.roots...)
	for i := 0; i < len(queue); i++ {
		for _, id := range p.next[queue[i]] {
			pending[id]--
			if pending[id] == 0 {
				queue = append(queue, id)
			}
		}
	}
	if len(queue) != len(p.nodes) {
		return nil, errors.New("普通连接不能形成环，请在节点中配置有上限的复检")
	}
	return p, nil
}

type Values map[string]json.RawMessage

func (k Kind) matches(raw json.RawMessage) bool {
	if bytes.Equal(raw, []byte("null")) {
		return false
	}
	switch k {
	case String:
		var v string
		return json.Unmarshal(raw, &v) == nil
	case Number:
		var v float64
		return json.Unmarshal(raw, &v) == nil
	case Boolean:
		var v bool
		return json.Unmarshal(raw, &v) == nil
	case Object:
		return len(raw) > 0 && raw[0] == '{' && json.Valid(raw)
	case Array:
		return len(raw) > 0 && raw[0] == '[' && json.Valid(raw)
	case Strings:
		var values []json.RawMessage
		if json.Unmarshal(raw, &values) != nil || values == nil {
			return false
		}
		for _, item := range values {
			if !String.matches(item) {
				return false
			}
		}
		return true
	}
	return false
}

// 校验实际模型或远程 Agent 的回复，拒绝额外、缺失、重复和错型字段。
func (s Signature) decode(raw []byte) (Values, error) {
	invalid := errors.New("签名字段必须封装在一个完整的 JSON 对象中")
	if len(raw) > maxOutput {
		return nil, errors.New("节点输出超过 32 KiB")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, invalid
	}
	values := Values{}
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return nil, invalid
		}
		key, ok := t.(string)
		var value json.RawMessage
		if !ok || dec.Decode(&value) != nil {
			return nil, invalid
		}
		kind := s.kind(key)
		if kind == "" {
			return nil, errors.New("JSON 对象含有签名以外的字段")
		}
		if values[key] != nil {
			return nil, fmt.Errorf("JSON 字段 %s 重复", key)
		}
		if !kind.matches(value) {
			return nil, fmt.Errorf("字段 %s 的值须为 %s 类型", key, kind)
		}
		values[key] = value
	}
	t, err := dec.Token()
	if err != nil || t != json.Delim('}') || dec.Decode(new(json.RawMessage)) != io.EOF {
		return nil, invalid
	}
	for _, f := range s {
		if values[f.Name] == nil {
			return nil, fmt.Errorf("缺少签名字段 %s（%s）", f.Name, f.Type)
		}
	}
	return values, nil
}
