import { useState, type ReactNode } from "react";
import { Plus, Trash2, X } from "lucide-react";
import {
  fieldTypes,
  labels,
  mappingError,
  mappingID,
  recordField,
  type Catalog,
  type Field,
  type FieldType,
  type FixedLoop,
  type LoopMember,
  type Mapping,
  type Workflow,
  type WorkflowNode,
  type Transform,
} from "./dsl";
export type Rename = { side: "inputs" | "outputs"; from: string; to: string };
export function Drawer({
  title,
  close,
  children,
}: {
  title: string;
  close: () => void;
  children: ReactNode;
}) {
  return (
    <section className="wf-drawer" aria-label={title}>
      <div className="wf-panel-title">
        <h2>{title}</h2>
        <button onClick={close} aria-label="关闭面板">
          <X size={17} />
        </button>
      </div>
      <div className="wf-drawer-body">{children}</div>
    </section>
  );
}
function SignatureEditor({
  title,
  fields,
  update,
}: {
  title: string;
  fields: Field[];
  update: (fields: Field[], index?: number) => void;
}) {
  function add() {
    let i = 1;
    while (fields.some((f) => f.name === "field" + i)) i++;
    update([...fields, { name: "field" + i, type: "string" }]);
  }
  return (
    <fieldset>
      <legend>{title}</legend>
      {fields.map((field, i) => (
        <div className="wf-field" key={i}>
          <input
            aria-label={title + "字段名 " + (i + 1)}
            value={field.name}
            maxLength={48}
            onChange={(e) =>
              update(
                fields.map((f, j) =>
                  j === i ? { ...f, name: e.target.value } : f,
                ),
                i,
              )
            }
          />
          <select
            aria-label={title + "类型 " + (i + 1)}
            value={field.type}
            onChange={(e) =>
              update(
                fields.map((f, j) =>
                  j === i ? { ...f, type: e.target.value as FieldType } : f,
                ),
              )
            }
          >
            {fieldTypes.map((k) => (
              <option key={k}>{k}</option>
            ))}
          </select>
          <button
            title="移除字段"
            aria-label={"移除 " + field.name}
            onClick={() => update(fields.filter((_, j) => j !== i))}
          >
            <X size={14} />
          </button>
        </div>
      ))}
      <button disabled={fields.length >= 8} className="wf-inline" onClick={add}>
        <Plus size={13} />
        添加字段
      </button>
    </fieldset>
  );
}
type Target = Pick<LoopMember, "agent" | "peer">;

function TargetSelect({
  target,
  catalog,
  update,
}: {
  target: Target;
  catalog: Catalog;
  update: (target: Target) => void;
}) {
  return (
    <label>
      执行目标
      <select
        value={
          target.peer
            ? "peer/" + target.peer
            : target.agent
              ? "agent/" + target.agent
              : ""
        }
        onChange={(e) => {
          const [kind, id] = e.target.value.split("/");
          update({
            agent: kind === "agent" ? id : undefined,
            peer: kind === "peer" ? id : undefined,
          });
        }}
      >
        <option value="">选择执行目标</option>
        {target.agent && !Object.hasOwn(catalog.agents, target.agent) && (
          <option disabled value={"agent/" + target.agent}>
            原执行目标不可用，请重新选择
          </option>
        )}
        <optgroup label="本机 Agent">
          {Object.entries(catalog.agents).map(([k, v]) => (
            <option key={k} value={"agent/" + k}>
              {v}
            </option>
          ))}
        </optgroup>
        {!!catalog.peers?.length && (
          <optgroup label="远程 A2A">
            {catalog.peers.map((k) => (
              <option key={k} value={"peer/" + k}>
                {k}
              </option>
            ))}
          </optgroup>
        )}
      </select>
    </label>
  );
}

function MembersEditor({
  loop,
  catalog,
  update,
}: {
  loop: FixedLoop;
  catalog: Catalog;
  update: (loop: FixedLoop) => void;
}) {
  function edit(index: number, patch: Partial<LoopMember>) {
    update({
      ...loop,
      output_member:
        patch.name !== undefined &&
        loop.output_member === loop.members[index].name
          ? patch.name
          : loop.output_member,
      members: loop.members.map((m, i) =>
        i === index ? { ...m, ...patch } : m,
      ),
    });
  }
  return (
    <fieldset>
      <legend>并行成员</legend>
      {loop.members.map((m, i) => (
        <fieldset key={i}>
          <legend>成员 {i + 1}</legend>
          <label>
            成员名称
            <input
              value={m.name}
              maxLength={80}
              onChange={(e) => edit(i, { name: e.target.value })}
            />
          </label>
          <TargetSelect
            target={m}
            catalog={catalog}
            update={(target) => edit(i, target)}
          />
          <label>
            角色与任务
            <textarea
              rows={3}
              value={m.role}
              onChange={(e) => edit(i, { role: e.target.value })}
            />
          </label>
          <button
            className="wf-inline"
            disabled={loop.members.length <= 1}
            onClick={() =>
              update({
                ...loop,
                output_member:
                  loop.output_member === m.name
                    ? undefined
                    : loop.output_member,
                members: loop.members.filter((_, j) => i !== j),
              })
            }
          >
            移除成员
          </button>
        </fieldset>
      ))}
      <button
        className="wf-inline"
        disabled={loop.members.length >= 4}
        onClick={() =>
          update({
            ...loop,
            members: [...loop.members, { name: "", role: "" }],
          })
        }
      >
        <Plus size={13} />
        添加成员
      </button>
    </fieldset>
  );
}

interface NodeProps {
  node: WorkflowNode;
  catalog: Catalog;
  update: (n: WorkflowNode, rename?: Rename) => void;
  remove: () => void;
  close: () => void;
}
export function PropertyDrawer({
  node: n,
  catalog,
  update,
  remove,
  close,
}: NodeProps) {
  const fixed = n.loop?.mode === "fixed" ? n.loop : undefined;
  const record = recordField(n);
  const agent = n.type === "agent" || (n.type === "loop" && !fixed);
  function switchMode(mode: string) {
    if (mode === "fixed") {
      update({
        ...n,
        agent: undefined,
        peer: undefined,
        role: "",
        outputs: [{ name: "transcript", type: "array" }],
        loop: {
          mode: "fixed",
          max_rounds: n.loop?.max_rounds ?? 3,
          members: [
            {
              name: catalog.agents[n.agent ?? ""] || n.peer || "",
              agent: n.agent,
              peer: n.peer,
              role: n.role,
            },
          ],
        },
      });
    } else {
      const member = fixed?.members[0];
      update({
        ...n,
        agent: member?.agent,
        peer: member?.peer,
        role: [n.role, member?.role].filter(Boolean).join("\n"),
        outputs: [
          { name: "text", type: "string" },
          { name: "verified", type: "boolean" },
        ],
        loop: {
          until: "verified",
          max_rounds: Math.min(8, Math.max(2, fixed?.max_rounds ?? 3)),
        },
      });
    }
  }
  function fields(side: "inputs" | "outputs", values: Field[], index?: number) {
    const rename =
      index === undefined
        ? undefined
        : { side, from: n[side][index].name, to: values[index].name };
    const next = { ...n, [side]: values };
    if (side === "outputs" && fixed) {
      const field =
        rename && record && rename.from === record ? rename.to : record;
      next.loop = {
        ...fixed,
        record_field: values.some(
          (f) =>
            f.name === field && (f.type === "array" || f.type === "string"),
        )
          ? field
          : "",
      };
    }
    if (side === "outputs" && n.loop && n.loop.mode !== "fixed") {
      let until = n.loop.until;
      if (rename?.from === until) until = rename.to;
      if (!values.some((f) => f.name === until && f.type === "boolean"))
        until = values.find((f) => f.type === "boolean")?.name ?? "";
      next.loop = { ...n.loop, until };
    }
    update(next, rename);
  }
  return (
    <Drawer title="节点属性" close={close}>
      <span className={"wf-kind k-" + n.type}>{labels[n.type]}</span>
      <label>
        节点名称
        <input
          value={n.name}
          maxLength={80}
          onChange={(e) => update({ ...n, name: e.target.value })}
        />
      </label>
      {n.type === "loop" && (
        <label>
          循环模式
          <select
            value={fixed ? "fixed" : "until"}
            onChange={(e) => switchMode(e.target.value)}
          >
            <option value="until">按条件复检</option>
            <option value="fixed">固定轮数 · 并行成员</option>
          </select>
        </label>
      )}
      {fixed && (
        <>
          <label>
            固定轮数
            <select
              value={fixed.max_rounds}
              onChange={(e) =>
                update({
                  ...n,
                  loop: { ...fixed, max_rounds: Number(e.target.value) },
                })
              }
            >
              {Array.from({ length: 20 }, (_, i) => (
                <option key={i + 1}>{i + 1}</option>
              ))}
            </select>
          </label>
          <label>
            共同任务
            <textarea
              rows={3}
              value={n.role}
              onChange={(e) => update({ ...n, role: e.target.value })}
            />
          </label>
          <MembersEditor
            loop={fixed}
            catalog={catalog}
            update={(loop) => update({ ...n, loop })}
          />
          <p>每轮成员读取相同的历史记录，全员完成后开始下一轮。</p>
        </>
      )}
      {agent && (
        <>
          <TargetSelect
            target={n}
            catalog={catalog}
            update={(target) => update({ ...n, ...target })}
          />
          <label>
            角色与任务
            <textarea
              rows={4}
              placeholder="此节点负责什么？"
              value={n.role}
              onChange={(e) => update({ ...n, role: e.target.value })}
            />
          </label>
        </>
      )}
      {n.type === "branch" ? (
        <>
          <label>
            分支数据类型
            <select
              value={n.inputs.find((f) => f.name === "value")!.type}
              onChange={(e) => {
                const type = e.target.value as FieldType;
                update({
                  ...n,
                  inputs: [
                    { name: "condition", type: "boolean" },
                    { name: "value", type },
                  ],
                  outputs: [
                    { name: "yes", type },
                    { name: "no", type },
                  ],
                });
              }}
            >
              {fieldTypes.map((k) => (
                <option key={k}>{k}</option>
              ))}
            </select>
          </label>
          <p>
            condition 为 true 时由 yes 输出 value，否则由 no
            输出。未命中分支的节点会跳过。
          </p>
        </>
      ) : (
        <>
          {n.type !== "start" && (
            <SignatureEditor
              title="输入签名"
              fields={n.inputs}
              update={(v, i) => fields("inputs", v, i)}
            />
          )}
          {n.type !== "end" && (
            <SignatureEditor
              title="输出签名"
              fields={n.outputs}
              update={(v, i) => fields("outputs", v, i)}
            />
          )}
        </>
      )}
      {fixed && (
        <>
          <label>
            完整记录输出字段
            <select
              value={record}
              onChange={(e) =>
                update({
                  ...n,
                  loop: { ...fixed, record_field: e.target.value },
                })
              }
            >
              <option value="">仅保存在任务记录中</option>
              {n.outputs
                .filter(
                  (f) => f.name && (f.type === "array" || f.type === "string"),
                )
                .map((f, i) => (
                  <option value={f.name} key={i}>
                    {f.name} · {f.type === "array" ? "逐轮数组" : "逐轮文本"}
                  </option>
                ))}
            </select>
          </label>
          {n.outputs.some((f) => f.name !== record) && (
            <>
              <label>
                输出整理成员
                <select
                  value={fixed.output_member ?? ""}
                  onChange={(e) =>
                    update({
                      ...n,
                      loop: {
                        ...fixed,
                        output_member: e.target.value || undefined,
                      },
                    })
                  }
                >
                  <option value="">
                    首位成员
                    {fixed.members[0]?.name
                      ? " · " + fixed.members[0].name
                      : ""}
                  </option>
                  {fixed.members
                    .filter((m) => m.name)
                    .map((m, i) => (
                      <option key={i}>{m.name}</option>
                    ))}
                </select>
              </label>
              <p>
                最后一轮结束后，额外调用此成员一次，依据完整记录生成其余输出字段。可在共同任务中说明每个字段的含义。
              </p>
            </>
          )}
        </>
      )}
      {n.type === "loop" && n.loop?.mode !== "fixed" && (
        <fieldset>
          <legend>复检条件</legend>
          <label>
            为 true 时结束
            <select
              value={n.loop?.until || ""}
              onChange={(e) =>
                update({
                  ...n,
                  loop: {
                    max_rounds: n.loop?.max_rounds ?? 3,
                    until: e.target.value,
                  },
                })
              }
            >
              <option value="">选择布尔输出</option>
              {n.outputs
                .filter((f) => f.type === "boolean")
                .map((f, i) => (
                  <option key={i}>{f.name}</option>
                ))}
            </select>
          </label>
          <label>
            最多轮数
            <select
              value={n.loop?.max_rounds}
              onChange={(e) =>
                update({
                  ...n,
                  loop: {
                    until:
                      n.loop && n.loop.mode !== "fixed" ? n.loop.until : "",
                    max_rounds: Number(e.target.value),
                  },
                })
              }
            >
              {[2, 3, 4, 5, 6, 7, 8].map((i) => (
                <option key={i}>{i}</option>
              ))}
            </select>
          </label>
        </fieldset>
      )}
      <button className="wf-danger" onClick={remove}>
        <Trash2 size={14} />
        移除节点
      </button>
    </Drawer>
  );
}
const rules: Record<Transform, string> = {
  identity: "原值传递",
  trim: "去除字符串首尾空白",
  parse: "解析 JSON 字符串",
  stringify: "序列化为 JSON 字符串",
};
export function EdgeDrawer({
  doc,
  edge,
  apply,
  remove,
  close,
}: {
  doc: Workflow;
  edge: Mapping;
  apply: (e: Mapping) => void;
  remove: () => void;
  close: () => void;
}) {
  const [draft, set] = useState(edge);
  const error = mappingError(doc, draft, mappingID(edge));
  return (
    <Drawer title="连接属性" close={close}>
      <p>可拖动字段行改接连线，也可在这里选择两端的节点和字段。</p>
      {(["from", "to"] as const).map((side) => {
        const source = side === "from";
        const field = source ? "output" : "input";
        return (
          <label key={side}>
            {source ? "来源端口" : "目标端口"}
            <select
              value={JSON.stringify([draft[side], draft[field]])}
              onChange={(e) => {
                const [id, name] = JSON.parse(e.target.value) as [
                  string,
                  string,
                ];
                set({ ...draft, [side]: id, [field]: name });
              }}
            >
              {doc.nodes.flatMap((n) =>
                n[source ? "outputs" : "inputs"].map((f) => {
                  const value = JSON.stringify([n.id, f.name]);
                  return (
                    <option key={value} value={value}>
                      {n.name} / {f.name} · {f.type}
                    </option>
                  );
                }),
              )}
            </select>
          </label>
        );
      })}
      <label>
        字段转换
        <select
          value={draft.transform ?? "identity"}
          onChange={(e) =>
            set({ ...draft, transform: e.target.value as Transform })
          }
        >
          {Object.entries(rules).map(([k, v]) => (
            <option key={k} value={k}>
              {v}
            </option>
          ))}
        </select>
      </label>
      {error && <p role="alert">{error}</p>}
      <button
        className="wf-primary"
        disabled={!!error}
        onClick={() => apply(draft)}
      >
        应用映射
      </button>
      <button className="wf-danger" onClick={remove}>
        <Trash2 size={14} />
        移除连接
      </button>
    </Drawer>
  );
}
