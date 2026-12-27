import { CalibrationGrid } from "./calibration";
import { useCallback, useEffect, useRef, useState } from "react";
import { ChoicePicker } from "./ui/ChoicePicker";
import {
  ErrorBox,
  Loading,
  PageTitle,
  useRead,
  type PageProps,
} from "./components";
import { HealthBadge, HealthDetails } from "./health";
import { text } from "./i18n";
import { WriteAttempt, prepareWrite, descriptionInput } from "./edit";
import type { Model, Resource } from "./pages";
type Snapshot = { version: number; text: string; model?: Model };
type VersionAdvance = { from: number; to: number };
type Props = PageProps & {
  canEdit: boolean;
  canEditProvider?: boolean;
  canReadProvider?: boolean;
  canTest?: boolean;
  onDirty: (value: boolean) => void;
  privacyPrompt?: boolean;
};
export function PromptEditor(props: Props) {
  const [refresh, setRefresh] = useState(0);
  const [dirty, setDirty] = useState(false);
  const onDirty = useCallback(
    (value: boolean) => {
      setDirty(value);
      props.onDirty(value);
    },
    [props.onDirty],
  );
  const state = useRead<{ text: string; version: number }>(
    props,
    props.privacyPrompt ? "privacy.prompt.get" : "prompt.get",
    {},
    refresh,
  );
  return (
    <>
      <PageTitle
        title={
          props.privacyPrompt
            ? text(props.lang, "Privacy prompt", "隐私提示词")
            : text(props.lang, "Routing prompt", "路由提示词")
        }
        description={text(
          props.lang,
          props.privacyPrompt
            ? "Guide the local privacy classifier."
            : "One balanced template. Your routing preferences.",
          props.privacyPrompt
            ? "调整本地敏感分类提示词。"
            : "一份均衡模板，表达你的选模偏好。",
        )}
      >
        <button
          disabled={state.loading || dirty}
          title={
            dirty
              ? text(
                  props.lang,
                  "Save your changes before refreshing.",
                  "请先保存修改再刷新。",
                )
              : undefined
          }
          onClick={() => setRefresh((value) => value + 1)}
        >
          {text(props.lang, "Refresh", "刷新")}
        </button>
      </PageTitle>
      {state.loading ? (
        <Loading />
      ) : state.error ? (
        <ErrorBox error={state.error} lang={props.lang} />
      ) : (
        state.data && (
          <Editor {...props} onDirty={onDirty} initial={state.data} />
        )
      )}
    </>
  );
}
export function ModelEditor(props: Props & { id: string }) {
  const state = useRead<Resource>(props, "models.get", { id: props.id });
  return state.loading ? (
    <Loading />
  ) : state.error ? (
    <ErrorBox error={state.error} lang={props.lang} />
  ) : (
    state.data && (
      <Editor
        {...props}
        initial={{
          version: state.data.version,
          text: state.data.resource.description,
          model: state.data.resource,
        }}
      />
    )
  );
}
function Editor(props: Props & { initial: Snapshot }) {
  const { client, lang, onError, onDirty, canEdit } = props;
  const [snapshot, setSnapshot] = useState(props.initial);
  const [draft, setDraft] = useState(props.initial.text);
  const [attempt, setAttempt] = useState<WriteAttempt | null>(null);
  const [providerAdvance, setProviderAdvance] = useState<VersionAdvance | null>(
    null,
  );
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>();
  const [notice, setNotice] = useState<"saved" | "reloaded" | null>(null);
  const alive = useRef(true);
  const working = useRef(false);
  useEffect(() => {
    alive.current = true;
    return () => {
      alive.current = false;
    };
  }, []);
  const unresolved = attempt?.state === "unknown";
  const conflict = attempt?.state === "conflict";
  const dirty = draft !== snapshot.text || unresolved || false;
  useEffect(() => {
    onDirty(dirty);
    return () => onDirty(false);
  }, [dirty, onDirty]);
  async function save(retry = false) {
    if (working.current) return;
    working.current = true;
    setBusy(true);
    setError(undefined);
    setNotice(null);
    const job = retry
      ? attempt!
      : new WriteAttempt(
          prepareWrite(
            snapshot.model
              ? "models.put"
              : props.privacyPrompt
                ? "privacy.prompt.put"
                : "prompt.put",
            snapshot.model
              ? descriptionInput(snapshot.model, draft)
              : { text: draft },
            snapshot.version,
            crypto.randomUUID(),
          ),
        );
    setAttempt(job);
    try {
      const result = await job.send<{ version: number }>(client);
      if (!alive.current) return;
      const submitted = JSON.parse(job.write.serialized).input;
      const fromVersion = JSON.parse(job.write.serialized).expected_version as number;
      if (snapshot.model) {
        setProviderAdvance({ from: fromVersion, to: result.data.version });
      }
      setSnapshot({
        ...snapshot,
        version: result.data.version,
        text: snapshot.model ? submitted.description : submitted.text,
        model: snapshot.model
          ? {
              ...submitted,
              health: snapshot.model.health,
              automatic_effort_levels: snapshot.model.automatic_effort_levels,
            }
          : undefined,
      });
      setNotice("saved");
    } catch (e) {
      if (alive.current) {
        setError(e);
        onError(e);
      }
    } finally {
      working.current = false;
      if (alive.current) setBusy(false);
    }
  }
  async function reload() {
    if (working.current) return;
    working.current = true;
    setBusy(true);
    setError(undefined);
    try {
      const result = snapshot.model
        ? await client.call<Resource>("models.get", {
            input: { id: snapshot.model.id },
          })
        : await client.call<{ version: number; text: string }>(
            props.privacyPrompt ? "privacy.prompt.get" : "prompt.get",
            {
              input: {},
            },
          );
      if (!alive.current) return;
      const data = result.data;
      const next: Snapshot =
        "resource" in data
          ? {
              version: data.version,
              text: data.resource.description,
              model: data.resource,
            }
          : data;
      setSnapshot(next);
      setAttempt(null);
      setNotice("reloaded");
    } catch (e) {
      if (alive.current) {
        setError(e);
        onError(e);
      }
    } finally {
      working.current = false;
      if (alive.current) setBusy(false);
    }
  }
  return (
    <section className="editor-card">
      {snapshot.model && (
        <>
          <h2>{snapshot.model.id}</h2>
          <div className="editor-meta">
            <small>
              {snapshot.model.provider_id} / {snapshot.model.upstream_name}
            </small>
            <span className="badge">
              {text(
                lang,
                snapshot.model.enabled ? "Enabled" : "Disabled",
                snapshot.model.enabled ? "已启用" : "已禁用",
              )}
            </span>
            <HealthBadge health={snapshot.model.health} lang={lang} />
          </div>
          <HealthDetails
            {...props}
            id={snapshot.model.id}
            health={snapshot.model.health}
            canTest={props.canTest ?? false}
            onHealth={(health) =>
              setSnapshot((s) => ({
                ...s,
                model: s.model ? { ...s.model, health } : undefined,
              }))
            }
          />
          {props.canReadProvider && (
            <ProviderDetails
              {...props}
              key={snapshot.model.provider_id}
              providerId={snapshot.model.provider_id}
              canEdit={props.canEditProvider ?? false}
              advance={providerAdvance}
              onVersionAdvance={({ from, to }) =>
                setSnapshot((s) =>
                  s.version === from ? { ...s, version: to } : s,
                )
              }
            />
          )}
          <div className="capabilities effort-tags">
            <span className="read-only">
              {text(lang, "Reasoning effort", "推理强度")}:
            </span>
            {snapshot.model.automatic_effort_levels?.length ? (
              snapshot.model.automatic_effort_levels.map((effort) => (
                <span className="badge" key={effort}>
                  {effort}
                </span>
              ))
            ) : (
              <span className="read-only">
                {text(lang, "Not configured", "未配置")}
              </span>
            )}
          </div>
          <div className="capabilities effort-tags">
            <span className="read-only">
              {text(lang, "Other tags:", "其他标签：")}
            </span>
            {Object.entries(snapshot.model.capabilities)
              .filter(([key]) => key !== "reasoning")
              .map(([k, v]) => (
                <span className="badge" key={k}>
                  {k}:{" "}
                  {typeof v === "object" && v !== null
                    ? JSON.stringify(v)
                    : String(v)}
                </span>
              ))}
          </div>
          <CalibrationGrid {...props} modelId={snapshot.model.id} />
          <p className="read-only">
            {text(
              lang,
              "Model mapping and capabilities are managed through the CLI.",
              "模型映射和能力通过 CLI 管理。",
            )}
          </p>
        </>
      )}
      <label htmlFor="editor-text">
        {text(
          lang,
          snapshot.model ? "Model description" : "Prompt content",
          snapshot.model ? "模型描述" : "提示词内容",
        )}
      </label>
      <textarea
        id="editor-text"
        value={draft}
        onChange={(e) => {
          setDraft(e.target.value);
          setNotice(null);
        }}
        readOnly={!canEdit}
        disabled={busy || unresolved}
        rows={snapshot.model ? 7 : 15}
      />
      {!canEdit && (
        <p className="read-only">
          {text(
            lang,
            "Editing is not available on this instance.",
            "此实例未提供编辑能力。",
          )}
        </p>
      )}
      {error != null && <ErrorBox error={error} lang={lang} />}{" "}
      {unresolved && (
        <div className="notice">
          {text(
            lang,
            "Save outcome is unknown. Retry the identical request within 24 hours, or read the latest configuration to reconcile. No automatic retry was made.",
            "保存结果未知。可在 24 小时内重试相同请求，或读取最新配置核对。系统没有自动重试。",
          )}
        </div>
      )}
      {notice === "saved" && (
        <p role="status" className="success">
          {text(lang, "Saved", "已保存")} · v{snapshot.version}
        </p>
      )}
      {notice === "reloaded" && (
        <div role="status" className="notice">
          {text(
            lang,
            "Latest version loaded. Your draft is retained. Compare it with the saved value below before saving again.",
            "已读取最新版本，草稿仍保留。再次保存前，请与下方已保存内容比较。",
          )}
          <pre>{snapshot.text}</pre>
        </div>
      )}
      <div className="editor-actions">
        <small>
          v{snapshot.version} ·{" "}
          {text(
            lang,
            dirty ? "Unsaved changes" : "Up to date",
            dirty ? "有未保存的修改" : "已是最新内容",
          )}
        </small>
        <div>
          {(conflict || unresolved) && (
            <button disabled={busy} onClick={reload}>
              {text(lang, "Read latest version", "读取最新版本")}
            </button>
          )}
          {unresolved ? (
            <button
              className="primary"
              disabled={busy}
              onClick={() => save(true)}
            >
              {text(lang, "Retry same request", "重试相同请求")}
            </button>
          ) : (
            canEdit && (
              <button
                className="primary"
                disabled={busy || !dirty || conflict}
                onClick={() => save()}
              >
                {text(
                  lang,
                  busy ? "Saving…" : "Save changes",
                  busy ? "正在保存…" : "保存修改",
                )}
              </button>
            )
          )}
        </div>
      </div>
    </section>
  );
}

function formatProviderProtocol(protocol: string | undefined, lang: PageProps["lang"]): string {
  switch (protocol) {
    case "openai_responses":
      return text(lang, "OpenAI Responses (openai_responses)", "OpenAI Responses (openai_responses)");
    case "anthropic":
      return text(lang, "Anthropic Messages (anthropic)", "Anthropic Messages (anthropic)");
    case "openai":
    case undefined:
    case "":
      return text(lang, "OpenAI Chat (openai)", "OpenAI Chat (openai)");
    default:
      return protocol;
  }
}

export function ProviderDetails(
  props: PageProps & {
    providerId: string;
    canEdit?: boolean;
    advance?: VersionAdvance | null;
    onVersionAdvance?: (advance: VersionAdvance) => void;
  },
) {
  const [refresh, setRefresh] = useState(0);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [advancedVersion, setAdvancedVersion] = useState<number | null>(null);
  const state = useRead<{
    version?: number;
    resource: Record<string, unknown> & {
      id?: string;
      base_url: string;
      protocol?: string;
    };
    endpoint?: string;
    api_key_masked?: string | null;
  }>(props, "providers.get", { id: props.providerId }, refresh);
  const loadedVersion = state.data?.version;
  useEffect(() => {
    setAdvancedVersion(null);
  }, [loadedVersion]);
  useEffect(() => {
    if (!props.advance) return;
    setAdvancedVersion((cur) => {
      const base = cur ?? loadedVersion;
      return base === props.advance!.from ? props.advance!.to : cur;
    });
  }, [props.advance, loadedVersion]);
  if (state.loading) return <Loading />;
  if (state.error) return <ErrorBox error={state.error} lang={props.lang} />;
  if (!state.data) return null;
  const current = state.data.resource.protocol || "openai";
  const effectiveVersion = advancedVersion ?? loadedVersion ?? 0;
  const items = [
    { value: "openai", label: formatProviderProtocol("openai", props.lang) },
    {
      value: "anthropic",
      label: formatProviderProtocol("anthropic", props.lang),
    },
    {
      value: "openai_responses",
      label: formatProviderProtocol("openai_responses", props.lang),
    },
  ];
  const saveProtocol = async (nextProtocol: string) => {
    if (nextProtocol === current || !state.data) return;
    setSaving(true);
    setError(null);
    try {
      const payload = { ...state.data.resource, protocol: nextProtocol };
      const attempt = new WriteAttempt(
        prepareWrite(
          "providers.put",
          payload,
          effectiveVersion,
          crypto.randomUUID(),
        ),
      );
      const result = await attempt.send<{ version: number }>(props.client);
      props.onVersionAdvance?.({
        from: effectiveVersion,
        to: result.data.version,
      });
      setRefresh((v) => v + 1);
    } catch (e) {
      setError(e);
    } finally {
      setSaving(false);
    }
  };
  return (
    <div className="provider-details">
      <div>
        <span>{text(props.lang, "Protocol", "协议")}: </span>
        {props.canEdit ? (
          <ChoicePicker
            label={text(props.lang, "Provider protocol", "供应商协议")}
            value={current}
            items={items}
            disabled={saving}
            onChange={(value) => void saveProtocol(value)}
          />
        ) : (
          formatProviderProtocol(current, props.lang)
        )}
      </div>
      {error != null && <ErrorBox error={error} lang={props.lang} />}
      <div>Endpoint: {state.data.endpoint ?? state.data.resource.base_url}</div>
      <div>
        API Key:{" "}
        {state.data.api_key_masked ?? text(props.lang, "Unavailable", "不可用")}
      </div>
    </div>
  );
}
