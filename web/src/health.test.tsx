import type { PageProps } from "./components";
import { act, fireEvent, render, screen } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import { HealthBadge, HealthDetails } from "./health";
import { descriptionInput } from "./edit";
import { APIError } from "./api";
it("shows localized health states and does not mistake missing data for unknown", () => {
  const { rerender } = render(
    <HealthBadge
      lang="en"
      health={{
        state: "isolated",
        last_success_at: null,
        last_failure_at: null,
        next_probe_at: null,
      }}
    />,
  );
  expect(screen.getByText("Isolated")).toBeInTheDocument();
  rerender(
    <HealthBadge
      lang="zh"
      health={{
        state: "unknown",
        last_success_at: null,
        last_failure_at: null,
        next_probe_at: null,
      }}
    />,
  );
  expect(screen.getByText("未知")).toBeInTheDocument();
  rerender(<HealthBadge lang="en" />);
  expect(screen.getByText("Health unavailable")).toBeInTheDocument();
});
it("does not send read-only health in description writes", () => {
  expect(
    descriptionInput(
      { id: "m", description: "old", health: { state: "isolated" } },
      "new",
    ),
  ).toEqual({ id: "m", description: "new" });
});

it("polls only visible health, resumes immediately and stops after unmount", async () => {
  vi.useFakeTimers();
  let visible = "visible";
  vi.spyOn(document, "visibilityState", "get").mockImplementation(
    () => visible as DocumentVisibilityState,
  );
  const health = {
    state: "healthy",
    last_success_at: null,
    last_failure_at: null,
    next_probe_at: null,
  };
  const call = vi.fn().mockResolvedValue({ data: { resource: { health } } });
  const onHealth = vi.fn();
  const { unmount } = render(
    <HealthDetails
      client={{ call } as unknown as PageProps["client"]}
      lang="en"
      id="m"
      canTest
      onError={vi.fn()}
      onHealth={onHealth}
    />,
  );
  try {
    expect(screen.queryByText("Refresh health")).not.toBeInTheDocument();
    await act(async () => {
      await vi.advanceTimersByTimeAsync(15000);
    });
    expect(call).toHaveBeenCalledTimes(1);
    expect(call.mock.calls[0][0]).toBe("models.get");
    expect(onHealth).toHaveBeenCalledWith(health);
    visible = "hidden";
    await act(async () => {
      await vi.advanceTimersByTimeAsync(30000);
    });
    expect(call).toHaveBeenCalledTimes(1);
    visible = "visible";
    await act(async () => {
      document.dispatchEvent(new Event("visibilitychange"));
    });
    expect(call).toHaveBeenCalledTimes(2);
    unmount();
    await vi.advanceTimersByTimeAsync(30000);
    expect(call).toHaveBeenCalledTimes(2);
  } finally {
    unmount();
    vi.restoreAllMocks();
    vi.useRealTimers();
  }
});

const isolatedHealth = {
  state: "isolated" as const,
  last_success_at: null,
  last_failure_at: "2026-12-12T06:30:18Z",
  next_probe_at: "2026-12-12T07:00:18Z",
};
const permissionFailure = {
  data: {
    ok: false,
    error: { code: "upstream_error" },
    diagnostic: {
      code: "upstream_permission",
      message: "Provider denied access",
      upstream_status: 403,
      upstream_code: "permission_denied_error",
      upstream_error: {
        body: {
          error: {
            type: "permission_denied_error",
            message:
              "Your current subscription does not have access to Kimi Code right now.",
          },
        },
        truncated: false,
        request_id: "upstream-check-1",
      },
    },
    health: isolatedHealth,
    persisted: true,
  },
  meta: { operation_id: "check-operation-1" },
};
function healthProps(call: ReturnType<typeof vi.fn>) {
  return {
    client: { call } as unknown as PageProps["client"],
    lang: "en" as const,
    id: "m",
    canTest: true,
    onError: vi.fn(),
    onHealth: vi.fn(),
  };
}
async function checkNow() {
  await act(async () => {
    fireEvent.click(screen.getByRole("button", { name: "Check now" }));
  });
}

it("shows probe permission details and operation ID without treating upstream 403 as a session failure", async () => {
  vi.useFakeTimers();
  const call = vi
    .fn()
    .mockImplementation(async (id: string) =>
      id === "models.test"
        ? permissionFailure
        : { data: { resource: { health: isolatedHealth } } },
    );
  const props = healthProps(call);
  const { unmount } = render(<HealthDetails {...props} />);
  try {
    await checkNow();
    expect(screen.getByRole("alert")).toHaveTextContent(
      "Provider denied access. Check model permissions.",
    );
    expect(screen.getByRole("alert")).toHaveTextContent("HTTP 403");
    expect(screen.getByRole("alert")).toHaveTextContent(
      "permission_denied_error",
    );
    expect(screen.getByRole("alert")).toHaveTextContent(
      "Your current subscription does not have access to Kimi Code right now.",
    );
    expect(screen.getByRole("alert")).toHaveTextContent("check-operation-1");
    expect(screen.getByRole("alert")).toHaveTextContent("upstream-check-1");
    expect(props.onHealth).toHaveBeenCalledWith(isolatedHealth);
    expect(props.onError).not.toHaveBeenCalled();
    await act(async () => {
      await vi.advanceTimersByTimeAsync(15000);
    });
    expect(call.mock.calls.at(-1)?.[0]).toBe("models.get");
    expect(screen.getByRole("alert")).toHaveTextContent(
      "permission_denied_error",
    );
  } finally {
    unmount();
    vi.useRealTimers();
  }
});

it("renders upstream HTML as literal text and displays truncation", async () => {
  const html = '<img src="bad" onerror="alert(1)"><script>alert(1)</script>';
  const call = vi.fn().mockImplementation(async (id: string) =>
    id === "models.test"
      ? {
          ...permissionFailure,
          data: {
            ...permissionFailure.data,
            diagnostic: {
              ...permissionFailure.data.diagnostic,
              upstream_error: { body: html, truncated: true },
            },
          },
        }
      : { data: { resource: { health: isolatedHealth } } },
  );
  const { container } = render(<HealthDetails {...healthProps(call)} />);
  await checkNow();
  expect(screen.getByRole("alert").querySelector("pre")?.textContent).toBe(
    html,
  );
  expect(container.querySelector("img, script")).toBeNull();
  expect(screen.getByRole("alert")).toHaveTextContent(
    "Details truncated due to size limit.",
  );
});

it("keeps the probe diagnostic when its following health refresh fails", async () => {
  const refreshError = new APIError("network_error");
  const call = vi
    .fn()
    .mockResolvedValueOnce(permissionFailure)
    .mockRejectedValueOnce(refreshError);
  const props = healthProps(call);
  render(<HealthDetails {...props} />);
  await checkNow();
  expect(screen.getByRole("alert")).toHaveTextContent(
    "permission_denied_error",
  );
  expect(screen.getByRole("alert")).toHaveTextContent("check-operation-1");
  expect(props.onError).toHaveBeenCalledWith(refreshError);
});

it("clears the failed probe when retrying and keeps only the successful result", async () => {
  let finishRetry: ((value: unknown) => void) | undefined;
  let probes = 0;
  const call = vi.fn().mockImplementation((id: string) => {
    if (id === "models.test") {
      probes++;
      return probes === 1
        ? Promise.resolve(permissionFailure)
        : new Promise((resolve) => {
            finishRetry = resolve;
          });
    }
    return Promise.resolve({ data: { resource: { health: isolatedHealth } } });
  });
  render(<HealthDetails {...healthProps(call)} />);
  await checkNow();
  expect(screen.getByRole("alert")).toHaveTextContent(
    "permission_denied_error",
  );
  await checkNow();
  expect(screen.queryByRole("alert")).not.toBeInTheDocument();
  expect(screen.getByRole("button", { name: "Checking…" })).toBeDisabled();
  await act(async () => {
    finishRetry?.({ data: { ok: true, health: isolatedHealth } });
  });
  expect(screen.getByRole("status")).toHaveTextContent(
    "Connection check succeeded.",
  );
  expect(screen.queryByText(/permission_denied_error/)).not.toBeInTheDocument();
});

it("clears probe errors when the model changes", async () => {
  const call = vi
    .fn()
    .mockImplementation(async (id: string) =>
      id === "models.test"
        ? permissionFailure
        : { data: { resource: { health: isolatedHealth } } },
    );
  const props = healthProps(call);
  const { rerender } = render(<HealthDetails {...props} />);
  await checkNow();
  expect(screen.getByRole("alert")).toBeInTheDocument();
  rerender(<HealthDetails {...props} id="another-model" />);
  expect(screen.queryByRole("alert")).not.toBeInTheDocument();
});

it("aborts an old model check and ignores its late failure after another model succeeds", async () => {
  let finishOld: ((value: unknown) => void) | undefined;
  let oldSignal: AbortSignal | undefined;
  const healthy = { ...isolatedHealth, state: "healthy" as const };
  const call = vi
    .fn()
    .mockImplementation(
      (
        id: string,
        envelope: { input: { id: string } },
        signal: AbortSignal,
      ) => {
        if (id === "models.test" && envelope.input.id === "m") {
          oldSignal = signal;
          return new Promise((resolve) => {
            finishOld = resolve;
          });
        }
        return Promise.resolve({
          data:
            id === "models.test"
              ? { ok: true, health: healthy }
              : { resource: { health: healthy } },
        });
      },
    );
  const props = healthProps(call);
  const { rerender } = render(<HealthDetails {...props} />);
  await checkNow();
  expect(screen.getByRole("button", { name: "Checking…" })).toBeDisabled();
  rerender(<HealthDetails {...props} id="another-model" />);
  expect(oldSignal?.aborted).toBe(true);
  expect(screen.getByRole("button", { name: "Check now" })).toBeEnabled();
  await checkNow();
  await act(async () => {
    finishOld?.(permissionFailure);
  });
  expect(screen.getByRole("status")).toHaveTextContent(
    "Connection check succeeded.",
  );
  expect(screen.queryByRole("alert")).not.toBeInTheDocument();
  expect(props.onHealth).not.toHaveBeenCalledWith(isolatedHealth);
  rerender(<HealthDetails {...props} id="third-model" />);
  expect(screen.queryByRole("status")).not.toBeInTheDocument();
});

it("localizes the error explanation while preserving the upstream message", async () => {
  const call = vi
    .fn()
    .mockImplementation(async (id: string) =>
      id === "models.test" ? permissionFailure : { data: { resource: {} } },
    );
  render(<HealthDetails {...healthProps(call)} lang="zh" />);
  await act(async () => {
    fireEvent.click(screen.getByRole("button", { name: "立即检测" }));
  });
  expect(screen.getByRole("alert")).toHaveTextContent(
    "供应商拒绝访问，请检查模型权限。",
  );
  expect(screen.getByRole("alert")).toHaveTextContent(
    "Your current subscription does not have access to Kimi Code right now.",
  );
  expect(screen.getByRole("alert")).toHaveTextContent("上游错误详情");
});

it("preserves legacy probe errors with an operation ID and forwards management authentication errors", async () => {
  const call = vi
    .fn()
    .mockResolvedValueOnce({
      data: { ok: false, error: { code: "upstream_error" } },
      meta: { operation_id: "legacy-check" },
    })
    .mockResolvedValueOnce({ data: { resource: {} } })
    .mockRejectedValueOnce(new APIError("unauthorized", 401, "auth-check"));
  const props = healthProps(call);
  render(<HealthDetails {...props} />);
  await checkNow();
  expect(screen.getByRole("alert")).toHaveTextContent(
    "Request failed. Please check the instance and try again.",
  );
  expect(screen.getByRole("alert")).toHaveTextContent("legacy-check");
  expect(props.onError).not.toHaveBeenCalled();
  await checkNow();
  expect(screen.getByRole("alert")).toHaveTextContent(
    "Credential expired or invalid.",
  );
  expect(props.onError).toHaveBeenCalledWith(
    expect.objectContaining({ code: "unauthorized", status: 401 }),
  );
});
