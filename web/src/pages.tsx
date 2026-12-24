import { AttemptUsage } from "./calibration";
import type { GenerationAttempt } from "./api";
import { useEffect, useState } from "react";
import {
  PageTitle,
  Empty,
  ErrorBox,
  Loading,
  NumberedPager,
  useRead,
  type PageProps,
} from "./components";
import { HealthBadge, type ModelHealth } from "./health";
import { text, type Lang } from "./i18n";
export type Model = {
  automatic_effort_levels?: string[];
  health?: ModelHealth;
  id: string;
  description: string;
  enabled: boolean;
  provider_id: string;
  upstream_name: string;
  location: string;
  capabilities: Record<string, unknown>;
  [key: string]: unknown;
};
export type Resource = { version: number; resource: Model };
export function Overview(props: PageProps) {
  const { lang } = props;
  const [refresh, setRefresh] = useState(0);
  const { data, error, loading } = useRead<{
    ready: boolean;
    version: number;
    enabled_models: number;
    healthy_models?: number;
    records_degraded: boolean;
    record_storage?: { maintenance: { degraded: boolean } };
  }>(props, "status.get", {}, refresh);
  return (
    <>
      <PageTitle
        title={text(
          lang,
          "A clear view of your router.",
          "路由状态，一目了然。",
        )}
        description={text(
          lang,
          "One instance. Shared controls for people and agents.",
          "一个实例，Agent 与人类共用管理能力。",
        )}
      >
        <button onClick={() => setRefresh((x) => x + 1)}>
          {text(lang, "Refresh", "刷新")}
        </button>
      </PageTitle>
      {loading ? (
        <Loading />
      ) : error ? (
        <ErrorBox error={error} lang={lang} />
      ) : (
        data && (
          <>
            <section className="status-panel">
              <div className="eyebrow">
                {text(lang, "INSTANCE STATUS", "实例状态")}
              </div>
              <h2>
                <span className={"dot " + (data.ready ? "green" : "")} />
                {text(
                  lang,
                  data.ready ? "Ready" : "Needs configuration",
                  data.ready ? "已就绪" : "待配置",
                )}
              </h2>
              <p>
                {text(
                  lang,
                  "Configuration readiness, not an upstream health check.",
                  "表示配置就绪，不代表上游健康检查已通过。",
                )}
              </p>
              <div className="facts">
                <div>
                  <small>{text(lang, "Enabled models", "已启用模型")}</small>
                  <strong>{data.enabled_models}</strong>
                </div>
                <div>
                  <small>{text(lang, "Healthy models", "健康模型")}</small>
                  <strong>{data.healthy_models ?? "—"}</strong>
                </div>
                <div>
                  <small>
                    {text(lang, "Configuration version", "配置版本")}
                  </small>
                  <strong>v{data.version}</strong>
                </div>
                <div>
                  <small>{text(lang, "Decision protocol", "决策协议")}</small>
                  <strong>System One</strong>
                </div>
              </div>
            </section>
            {data.records_degraded && (
              <div className="notice error">
                {text(
                  lang,
                  "Routing record storage is degraded. Generation can continue, but records may be missing.",
                  "路由记录存储已降级。生成仍可继续，但记录可能缺失。",
                )}
              </div>
            )}
            {data.record_storage?.maintenance.degraded && (
              <div className="notice error">
                {text(
                  lang,
                  "Record retention cleanup is delayed. Expired records or failure captures may remain longer than configured.",
                  "记录保留清理已延迟。过期的路由记录或失败捕获可能超出配置的保留期限。",
                )}
              </div>
            )}
            <section className="guidance">
              <h3>
                {text(
                  lang,
                  "Built for agents. Open to you.",
                  "Agent 优先，人类随时辅助。",
                )}
              </h3>
              <p>
                {text(
                  lang,
                  "Configure providers and models through the CLI. Use this workspace to refine descriptions, adjust routing preferences and inspect results.",
                  "通过 CLI 配置供应商和模型，在这里调整模型描述与路由偏好，查看调用结果。",
                )}
              </p>
              <code>jev-router schema</code>
              <code>jev-router schema models.put</code>
            </section>
          </>
        )
      )}
    </>
  );
}
export function Models(
  props: PageProps & {
    canEdit: boolean;
    hasUnsavedChanges?: () => boolean;
    onDirty: (dirty: boolean) => void;
    renderEditor?: (id: string) => React.ReactNode;
  },
) {
  const { lang } = props;
  const [page, setPage] = useState(1);
  const [pageSize, setPageSize] = useState(20);
  const [search, setSearch] = useState("");
  const query = search.trim();
  const highlight = (value: string) => (
    <SearchHighlight value={value} query={query} />
  );
  const [selected, setSelected] = useState("");
  const [listRevision, setListRevision] = useState(0);
  const { data, error, loading } = useRead<{
    items: Model[];
    total: number;
    next_cursor: string;
    version: number;
  }>(
    props,
    "models.list",
    {
      offset: (page - 1) * pageSize,
      limit: pageSize,
      sort: "enabled_first",
      ...(query ? { query, language: lang } : {}),
    },
    listRevision,
  );
  useEffect(() => {
    if (data?.total !== undefined) {
      const lastPage = Math.max(1, Math.ceil(data.total / pageSize));
      if (page > lastPage) setPage(lastPage);
    }
  }, [data?.total, page, pageSize]);
  return (
    <>
      <PageTitle
        title={text(lang, "Models", "模型")}
        description={text(
          lang,
          "Describe what each model does best. Capabilities stay explicit.",
          "用描述表达模型专长，用能力声明约束输入。",
        )}
      >
        {!selected && (
          <div className="model-list-actions">
            <input
              type="search"
              aria-label={text(lang, "Search models", "搜索模型")}
              placeholder={text(lang, "Search models…", "搜索模型…")}
              value={search}
              maxLength={256}
              onChange={(event) => {
                setSearch(event.target.value);
                setPage(1);
              }}
            />
            <button
              disabled={loading}
              onClick={() => {
                setPage(1);
                setListRevision((value) => value + 1);
              }}
            >
              {text(lang, "Refresh", "刷新")}
            </button>
          </div>
        )}
      </PageTitle>
      {selected ? (
        <>
          <button
            className="back"
            onClick={() => {
              if (
                !props.hasUnsavedChanges?.() ||
                window.confirm(
                  text(
                    lang,
                    "Return to the model list? Unsaved changes will be lost.",
                    "返回模型列表？未保存的修改将丢失。",
                  ),
                )
              ) {
                props.onDirty(false);
                setSelected("");
                setListRevision((value) => value + 1);
              }
            }}
          >
            ← {text(lang, "All models", "全部模型")}
          </button>
          {props.renderEditor ? (
            props.renderEditor(selected)
          ) : (
            <ModelRead {...props} id={selected} />
          )}
        </>
      ) : loading ? (
        <Loading />
      ) : error ? (
        <ErrorBox error={error} lang={lang} />
      ) : (
        data && (
          <>
            <div className="section-label">
              {text(lang, "MODEL REGISTRY", "模型列表")}{" "}
              <span>v{data.version}</span>
            </div>
            {!data.items.length ? (
              <Empty
                title={
                  query
                    ? text(lang, "No matching models", "没有匹配的模型")
                    : text(lang, "No models configured", "尚未配置模型")
                }
                detail={
                  query
                    ? text(
                        lang,
                        "Try another search or clear the search field.",
                        "请更换关键词或清空搜索框。",
                      )
                    : text(
                        lang,
                        "Use jev-router schema models.put to get started.",
                        "使用 jev-router schema models.put 开始配置。",
                      )
                }
              />
            ) : (
              <div className="model-list">
                {data.items.map((m) => (
                  <button
                    key={m.id}
                    className="model-row"
                    onClick={() => setSelected(m.id)}
                  >
                    <div className="model-monogram">
                      {m.id.slice(0, 1).toUpperCase()}
                    </div>
                    <div className="model-copy">
                      <h3>
                        {highlight(m.id)}
                        <span
                          className={
                            "badge " + (m.enabled ? "enabled" : "disabled")
                          }
                        >
                          {highlight(
                            text(
                              lang,
                              m.enabled ? "Enabled" : "Disabled",
                              m.enabled ? "已启用" : "已禁用",
                            ),
                          )}
                        </span>
                        <HealthBadge health={m.health} lang={lang} />
                      </h3>
                      <p
                        className={
                          query &&
                          m.description
                            .toLowerCase()
                            .includes(query.toLowerCase())
                            ? "search-expanded"
                            : undefined
                        }
                      >
                        {highlight(
                          m.description ||
                            text(lang, "No description yet", "暂无描述"),
                        )}
                      </p>
                      <div className="model-details">
                        <small>
                          {highlight(`${m.provider_id} / ${m.upstream_name}`)}
                        </small>

                        {m.location && (
                          <span className="badge">{highlight(m.location)}</span>
                        )}
                        {m.capabilities.tools === true && (
                          <span className="badge">
                            {highlight(text(lang, "Tools", "工具"))}
                          </span>
                        )}
                        {m.capabilities.images === true && (
                          <span className="badge">
                            {highlight(text(lang, "Images", "图片"))}
                          </span>
                        )}
                        {m.capabilities.structured_output === true && (
                          <span className="badge">
                            {highlight(
                              text(lang, "Structured output", "结构化输出"),
                            )}
                          </span>
                        )}
                      </div>
                    </div>
                    <span aria-hidden>↗</span>
                  </button>
                ))}
              </div>
            )}
            <NumberedPager
              lang={lang}
              total={data.total ?? data.items.length}
              page={page}
              pageSize={pageSize}
              onPage={setPage}
              onPageSize={(size) => {
                setPageSize(size);
                setPage(1);
              }}
            />
          </>
        )
      )}
    </>
  );
}
export function ModelRead(props: PageProps & { id: string }) {
  const { data, error, loading } = useRead<Resource>(props, "models.get", {
    id: props.id,
  });
  return loading ? (
    <Loading />
  ) : error ? (
    <ErrorBox error={error} lang={props.lang} />
  ) : (
    <pre>{JSON.stringify(data?.resource, null, 2)}</pre>
  );
}
export function PromptRead(props: PageProps) {
  const { data, error, loading } = useRead<{ text: string; version: number }>(
    props,
    "prompt.get",
  );
  return (
    <>
      <PageTitle
        title={text(props.lang, "Routing prompt", "路由提示词")}
        description={text(
          props.lang,
          "One balanced template. Your routing preferences.",
          "一份均衡模板，表达你的选模偏好。",
        )}
      />
      {loading ? (
        <Loading />
      ) : error ? (
        <ErrorBox error={error} lang={props.lang} />
      ) : (
        <pre className="prompt-read">{data?.text}</pre>
      )}
    </>
  );
}
function recordTimeFormatter(lang: Lang) {
  const dateFormatter = new Intl.DateTimeFormat(
    lang === "zh" ? "zh-CN" : "en-US",
    {
      year: "numeric",
      month: "2-digit",
      day: "2-digit",
      hour: "2-digit",
      minute: "2-digit",
      second: "2-digit",
      hourCycle: "h23",
      timeZoneName: "shortOffset",
    },
  );
  return (value: unknown) => {
    if (typeof value !== "string" || !value) return "—";
    const date = new Date(value);
    return Number.isNaN(date.getTime()) ? value : dateFormatter.format(date);
  };
}
type TurnRecord = {
  attempts?: GenerationAttempt[];
  request_id: string;
  query_id?: string;
  turn_count?: number;
  created_at?: string;
  request_summary?: string;
  model_id?: string;
  effective_effort?: string;
  decision_ms?: number;
  path?: string;
  outcome?: string;
};
type RecordPage = { records: TurnRecord[]; total: number; next_cursor: string };

function TurnResult({ lang, outcome }: { lang: Lang; outcome?: string }) {
  if (outcome === "success")
    return (
      <span className="record-result-success">
        {text(lang, "Success", "成功")}
      </span>
    );
  if (outcome === "error")
    return (
      <span className="record-result-error">
        {text(lang, "Failed", "失败")}
      </span>
    );
  return <span>{outcome || "—"}</span>;
}

function QueryTurns({ queryId, ...props }: PageProps & { queryId: string }) {
  const { lang } = props;
  const [page, setPage] = useState(1);
  const [refresh, setRefresh] = useState(0);
  const limit = 20;
  const offset = (page - 1) * limit;
  const { data, loading, error } = useRead<RecordPage>(
    props,
    "records.list",
    { query_id: queryId, limit, offset },
    refresh,
  );
  const format = recordTimeFormatter(lang);
  if (loading) return <Loading />;
  if (error)
    return (
      <>
        <ErrorBox lang={lang} error={error} />
        <button onClick={() => setRefresh((x) => x + 1)}>
          {text(lang, "Retry", "重试")}
        </button>
      </>
    );
  return (
    <div className="query-turns">
      {data?.records.map((r, i) => (
        <details key={r.request_id}>
          <summary>
            <span className="turn-name">Turn {offset + i + 1}</span>
            <span className="turn-request">
              {r.request_id}
              <small>{format(r.created_at)}</small>
            </span>
            <span>{r.model_id || "—"}</span>
            <span>
              {r.effective_effort ? (
                <span className="badge">{r.effective_effort}</span>
              ) : (
                "—"
              )}
            </span>
            <span className="badge">
              {r.path === "tool_continuation_reuse"
                ? text(lang, "Reuse", "复用")
                : r.path || "—"}
            </span>
            <span>
              {typeof r.decision_ms === "number" ? r.decision_ms + " ms" : "—"}
            </span>
            <TurnResult lang={lang} outcome={r.outcome} />
          </summary>
          <AttemptUsage attempts={r.attempts} lang={lang} />
          <pre>{JSON.stringify(r, null, 2)}</pre>
        </details>
      ))}
      {!data?.records.length && (
        <p>{text(lang, "No retained turns.", "暂无保留的 Turn。")}</p>
      )}
      {(page > 1 || !!data?.next_cursor) && (
        <div className="pager">
          <button disabled={page === 1} onClick={() => setPage(page - 1)}>
            {text(lang, "Previous", "上一页")}
          </button>
          <button
            disabled={!data?.next_cursor}
            onClick={() => setPage(page + 1)}
          >
            {text(lang, "Next", "下一页")}
          </button>
        </div>
      )}
    </div>
  );
}
function QueryRow({
  record: r,
  format,
  ...props
}: PageProps & {
  record: TurnRecord;
  format: ReturnType<typeof recordTimeFormatter>;
}) {
  const [open, setOpen] = useState(false);
  const id = r.query_id || r.request_id;
  const { lang } = props;
  return (
    <>
      <tr className={open ? "query-open" : undefined}>
        <td>
          <button
            type="button"
            className="query-toggle"
            aria-expanded={open}
            onClick={() => setOpen(!open)}
          >
            {id}
          </button>
          <small title={r.created_at}>{format(r.created_at)}</small>
        </td>
        <td className="request-summary">
          <span className="request-summary-text">
            {r.request_summary || "—"}
          </span>
        </td>
        <td>{r.turn_count ?? 1}</td>
        <td>{r.model_id || "—"}</td>
        <td>
          <TurnResult lang={lang} outcome={r.outcome} />
        </td>
      </tr>
      {open && (
        <tr>
          <td className="turn-panel" colSpan={5}>
            <div className="turn-labels">
              <span>Turn</span>
              <span>{text(lang, "Request / time", "请求 / 时间")}</span>
              <span>{text(lang, "Model", "模型")}</span>
              <span>{text(lang, "Reasoning effort", "推理强度")}</span>
              <span>{text(lang, "Path", "选择路径")}</span>
              <span>{text(lang, "Model selection time", "选模型耗时")}</span>
              <span>{text(lang, "Result", "结果")}</span>
            </div>
            <QueryTurns {...props} queryId={id} />
          </td>
        </tr>
      )}
    </>
  );
}
export function Records(props: PageProps) {
  const { lang } = props;
  const formatTime = recordTimeFormatter(lang);
  const [page, setPage] = useState(1);
  const [pageSize, setPageSize] = useState(20);
  const [refresh, setRefresh] = useState(0);
  const { data, error, loading } = useRead<RecordPage>(
    props,
    "records.list",
    { group_by: "query", offset: (page - 1) * pageSize, limit: pageSize },
    refresh,
  );
  useEffect(() => {
    if (data?.total !== undefined) {
      const lastPage = Math.max(1, Math.ceil(data.total / pageSize));
      if (page > lastPage) setPage(lastPage);
    }
  }, [data?.total, page, pageSize]);
  return (
    <>
      <PageTitle
        title={text(lang, "Routing records", "路由记录")}
        description={text(
          lang,
          "Expand a query to see each turn, then select a turn to inspect its JSON.",
          "展开 Query 查看各轮选模详情，点击 Turn 查看完整记录。",
        )}
      >
        <button
          onClick={() => {
            setPage(1);
            setRefresh((x) => x + 1);
          }}
        >
          {text(lang, "Refresh", "刷新")}
        </button>
      </PageTitle>
      {loading ? (
        <Loading />
      ) : error ? (
        <ErrorBox error={error} lang={lang} />
      ) : data && !data.records.length ? (
        <Empty
          title={text(lang, "No routing records yet", "暂无路由记录")}
          detail={text(
            lang,
            "Requests sent through the inference API will appear here.",
            "通过推理 API 发起请求后，可在这里查看记录。",
          )}
        />
      ) : (
        data && (
          <>
            <div className="table-wrap">
              <table>
                <thead>
                  <tr>
                    {[
                      text(lang, "Query / time", "Query / 时间"),
                      text(lang, "Query summary", "Query 摘要"),
                      "Turns",
                      text(lang, "Latest model", "最近模型"),
                      text(lang, "Latest result", "最近结果"),
                    ].map((x) => (
                      <th key={x}>{x}</th>
                    ))}
                  </tr>
                </thead>
                <tbody>
                  {data.records.map((r) => (
                    <QueryRow
                      {...props}
                      key={r.query_id || r.request_id}
                      format={formatTime}
                      record={r}
                    />
                  ))}
                </tbody>
              </table>
            </div>
            <NumberedPager
              lang={lang}
              kind="records"
              total={data.total ?? data.records.length}
              page={page}
              pageSize={pageSize}
              onPage={setPage}
              onPageSize={(size) => {
                setPageSize(size);
                setPage(1);
              }}
            />
          </>
        )
      )}
    </>
  );
}

function SearchHighlight({ value, query }: { value: string; query: string }) {
  if (!query) return <>{value}</>;
  const lower = value.toLowerCase();
  const needle = query.toLowerCase();
  const parts: React.ReactNode[] = [];
  let position = 0;
  let match = lower.indexOf(needle);
  while (match !== -1) {
    parts.push(value.slice(position, match));
    parts.push(
      <mark key={match}>{value.slice(match, match + query.length)}</mark>,
    );
    position = match + query.length;
    match = lower.indexOf(needle, position);
  }
  parts.push(value.slice(position));
  return <>{parts}</>;
}

export function PrivacyRecords(props: PageProps) {
  const { lang } = props;
  const formatTime = recordTimeFormatter(lang);
  const [page, setPage] = useState(1);
  const [pageSize, setPageSize] = useState(20);
  const [refresh, setRefresh] = useState(0);
  const { data, error, loading } = useRead<{
    records: Array<Record<string, unknown>>;
    total: number;
  }>(
    props,
    "records.list",
    { offset: (page - 1) * pageSize, limit: pageSize, privacy_only: true },
    refresh,
  );
  useEffect(() => {
    if (data?.total !== undefined)
      setPage((value) =>
        Math.min(value, Math.max(1, Math.ceil(data.total / pageSize))),
      );
  }, [data?.total, pageSize]);
  const outcomeLabel = (value: unknown) =>
    value === "non_sensitive"
      ? text(lang, "Non-sensitive", "非敏感")
      : value === "sensitive"
        ? text(lang, "Sensitive", "敏感")
        : value === "uncertain"
          ? text(lang, "Uncertain", "不确定")
          : "—";
  const restrictionLabel = (value: unknown) =>
    value === "local_only"
      ? text(lang, "Local only", "仅本地")
      : value === "unrestricted"
        ? text(lang, "Unrestricted", "不限制")
        : "—";
  const failureLabel = (value: unknown) =>
    value === "classification_unavailable"
      ? text(lang, "Classification unavailable", "分类不可用")
      : "—";
  return (
    <>
      <PageTitle
        title={text(lang, "Privacy records", "隐私记录")}
        description={text(
          lang,
          "Privacy classification for routing requests.",
          "查看路由请求的敏感分类结果。",
        )}
      >
        <button
          onClick={() => {
            setPage(1);
            setRefresh((value) => value + 1);
          }}
        >
          {text(lang, "Refresh", "刷新")}
        </button>
      </PageTitle>
      {loading ? (
        <Loading />
      ) : error ? (
        <ErrorBox error={error} lang={lang} />
      ) : !data?.records.length ? (
        <Empty
          title={text(lang, "No privacy records yet", "暂无隐私记录")}
          detail={text(
            lang,
            "Requests evaluated by privacy routing will appear here.",
            "经过隐私路由评估的请求会显示在这里。",
          )}
        />
      ) : (
        <>
          <div className="table-wrap">
            <table>
              <thead>
                <tr>
                  {[
                    text(lang, "Request / time", "请求 / 时间"),
                    text(lang, "Classification", "分类结果"),
                    text(lang, "Duration", "分类耗时"),
                    text(lang, "Restriction", "路由限制"),
                    text(lang, "Failure", "失败原因"),
                  ].map((label) => (
                    <th key={label}>{label}</th>
                  ))}
                </tr>
              </thead>
              <tbody>
                {data.records.map((record) => (
                  <tr key={String(record.request_id)}>
                    <td>
                      <details>
                        <summary className="request-id">
                          {String(record.request_id)}
                        </summary>
                        <pre>{JSON.stringify(record, null, 2)}</pre>
                      </details>
                      <small title={String(record.created_at ?? "")}>
                        {formatTime(record.created_at)}
                      </small>
                    </td>
                    <td>{outcomeLabel(record.privacy_outcome)}</td>
                    <td>
                      {typeof record.privacy_duration_ms === "number"
                        ? `${record.privacy_duration_ms} ms`
                        : "—"}
                    </td>
                    <td>{restrictionLabel(record.privacy_restriction)}</td>
                    <td>{failureLabel(record.privacy_failure)}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
          <NumberedPager
            lang={lang}
            kind="records"
            total={data.total}
            page={page}
            pageSize={pageSize}
            onPage={setPage}
            onPageSize={(size) => {
              setPageSize(size);
              setPage(1);
            }}
          />
        </>
      )}
    </>
  );
}
