import { useState } from "react";
import type { CalibrationGroup, GenerationAttempt } from "./api";
import { ErrorBox, Loading, useRead, type PageProps } from "./components";
import { text, type Lang } from "./i18n";
import { ChoicePicker } from "./ui/ChoicePicker";

const labels: Record<string, [string, string]> = {
  base: ["Base", "基础"],
  manual: ["Manual", "人工"],
  dynamic: ["Dynamic", "动态"],
  exact: ["Exact", "精确"],
  passed: ["Passed", "通过"],
  rejected: ["Rejected", "未通过"],
  insufficient_evidence: ["Insufficient evidence", "证据不足"],
  stale: ["Stale", "已失效"],
  unchanged: ["Unchanged", "无变化"],
  incomplete: ["Incomplete", "不完整"],
  active: ["Active", "生效"],
  validating: ["Validating", "验证中"],
  disabled: ["Disabled", "已关闭"],
  collecting: ["Collecting", "采集中"],
  degraded: ["Degraded", "已降级"],
  text: ["Text", "文本"],
  tools: ["Tools", "工具"],
  short: ["Short", "短"],
  medium: ["Medium", "中"],
  long: ["Long", "长"],
  extra_long: ["Extra long", "超长"],
};
function label(lang: Lang, key: string) {
  return labels[key] ? text(lang, ...labels[key]) : key;
}
const methods = [
  { value: "semantic_bytes_v1", label: "Chat" },
  { value: "native_messages_bytes_v1", label: "Messages" },
];
export function CalibrationGrid(props: PageProps & { modelId: string }) {
  const { lang, modelId } = props;
  const [method, setMethod] = useState(methods[0].value);
  const [refresh, setRefresh] = useState(0);
  const { loading, error, data } = useRead<{ groups: CalibrationGroup[] }>(
    props,
    "calibration.get",
    { model_id: modelId },
    refresh,
  );
  const title = text(lang, "Context calibration", "上下文校准");
  return (
    <section className="calibration" aria-label={title}>
      <div className="calibration-heading">
        <strong>{title}</strong>
        <ChoicePicker
          label={text(lang, "Estimator", "估算方式")}
          items={methods}
          value={method}
          onChange={setMethod}
        />
        <button
          type="button"
          disabled={loading}
          onClick={() => setRefresh((x) => x + 1)}
        >
          {error ? text(lang, "Retry", "重试") : text(lang, "Refresh", "刷新")}
        </button>
      </div>
      {loading ? (
        <Loading />
      ) : error ? (
        <ErrorBox error={error} lang={lang} />
      ) : (
        ["text", "tools"].map((profile) => (
          <div key={profile} className="calibration-row">
            <strong>{label(lang, profile)}</strong>
            {["short", "medium", "long", "extra_long"].map((bucket) => {
              const g = data?.groups?.find(
                (x) =>
                  x.method === method &&
                  x.profile === profile &&
                  x.length_bucket === bucket,
              );
              return (
                <div key={bucket} className="calibration-cell">
                  <span>{label(lang, bucket)}</span>
                  {g ? (
                    <>
                      <b>
                        {g.factor_bps / 10000}× · {label(lang, g.source)}
                        {g.level && " L" + g.level}
                        {g.level &&
                          g.level < 3 &&
                          text(lang, " (inherited)", "（继承）")}
                      </b>
                      <small>
                        {label(lang, g.state)} · {g.queries}{" "}
                        {text(lang, "queries", "条查询")}
                      </small>
                      <details>
                        <summary>{text(lang, "Evidence", "校准依据")}</summary>
                        <small>
                          {text(
                            lang,
                            "Model / profile / bucket",
                            "模型 / 类型 / 分桶",
                          )}{" "}
                          · {g.node_queries?.join(" / ") ?? "—"}
                        </small>
                        {g.generation && (
                          <small>
                            {text(lang, "Generation", "代次")} {g.generation}
                          </small>
                        )}
                        {g.expires_at && (
                          <small>
                            {text(lang, "Expires", "到期")}{" "}
                            {new Date(g.expires_at).toLocaleString(lang)}
                          </small>
                        )}
                        {g.candidates?.map((c) => (
                          <small key={c.level}>
                            L{c.level} · {label(lang, c.status)} ·{" "}
                            {c.metrics.queries}{" "}
                            {text(lang, "queries", "条查询")} ·{" "}
                            {text(
                              lang,
                              "Near fits / overflows",
                              "临界可容纳 / 超限",
                            )}{" "}
                            {c.metrics.near_fits} / {c.metrics.near_overflows}
                          </small>
                        ))}
                      </details>
                    </>
                  ) : (
                    <span>—</span>
                  )}
                </div>
              );
            })}
          </div>
        ))
      )}
    </section>
  );
}
export function AttemptUsage({
  attempts,
  lang,
}: {
  attempts?: GenerationAttempt[];
  lang: Lang;
}) {
  return (
    <>
      {attempts
        ?.filter((a) => a.context_usage || a.stage === "generation")
        .map((a) => {
          const u = a.context_usage;
          return (
            <div key={a.index} className="attempt-usage">
              <strong>
                #{a.index} {a.model_id}
              </strong>
              {u ? (
                <>
                  <span>
                    {text(lang, "Estimated input", "估算输入")}{" "}
                    {u.estimated_input_tokens} → {u.adjusted_input_tokens}
                  </span>
                  <span>
                    {text(lang, "Actual input", "实际输入")}{" "}
                    {u.actual_input_tokens ?? "—"}
                  </span>
                  <span>
                    {text(lang, "Output reserve", "输出预留")}{" "}
                    {u.output_reserve}
                  </span>
                  <span>
                    {label(lang, u.source)} · {u.factor_bps / 10000}×{" "}
                    {u.feedback_only &&
                      text(lang, "(feedback only)", "（仅反馈）")}
                  </span>
                </>
              ) : (
                <span>
                  {text(lang, "Input usage unavailable", "无输入用量")}
                </span>
              )}
            </div>
          );
        })}
    </>
  );
}
