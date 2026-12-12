import { test, expect, type APIRequestContext } from "@playwright/test";
const headers = { Authorization: "Bearer ui-test-settings" };
async function write(request: APIRequestContext, id: string, input: unknown) {
  const s = await request.post("/admin/v1/call/status.get", {
    headers,
    data: { input: {} },
  });
  const r = await request.post(`/admin/v1/call/${id}`, {
    headers,
    data: {
      input,
      expected_version: (await s.json()).data.version,
      idempotency_key: crypto.randomUUID(),
    },
  });
  expect(r.ok()).toBeTruthy();
}
test("health sits beside enabled and a manual check restores an isolated model", async ({
  page,
  request,
}) => {
  await write(request, "providers.put", {
    id: "health",
    base_url: "http://127.0.0.1:18764/v1",
    secret_ref: "env:UI_PROVIDER_KEY",
  });
  await write(request, "models.put", {
    id: "health-model",
    provider_id: "health",
    upstream_name: "health-test",
    description: "Health test",
    enabled: true,
    location: "cloud",
    capabilities: {
      context_limit: 8192,
      tools: false,
      images: false,
      structured_output: false,
    },
  });
  const failed = await request.post("/v1/chat/completions", {
    headers: { Authorization: "Bearer ui-test-inference" },
    data: {
      model: "health-model",
      messages: [{ role: "user", content: "fail" }],
    },
  });
  expect(failed.status()).toBe(429);
  await page.goto("/dashboard/");
  await page.getByLabel("Settings credential").fill("ui-test-settings");
  await page
    .getByRole("button", { name: "Connect to instance", exact: true })
    .click();
  await page.getByRole("button", { name: "Models", exact: true }).click();
  const row = page.locator(".model-row").filter({ hasText: "health-model" });
  await expect(row.locator(".badge.enabled + .health-isolated")).toBeVisible();
  await row.click();
  await expect(page.getByText("Isolated", { exact: true })).toBeVisible();
  await expect(
    page.getByRole("button", { name: "Refresh health" }),
  ).toHaveCount(0);
  const summary = page.locator(".health-summary");
  const detailsBox = await summary.locator("dl").boundingBox();
  const buttonBox = await summary
    .getByRole("button", { name: "Check now", exact: true })
    .boundingBox();
  expect(detailsBox).not.toBeNull();
  expect(buttonBox).not.toBeNull();
  expect(buttonBox!.x).toBeGreaterThan(detailsBox!.x + detailsBox!.width);
  expect(Math.abs(buttonBox!.y - detailsBox!.y)).toBeLessThan(2);
  await page.getByRole("button", { name: "Check now", exact: true }).click();
  await expect(page.getByText("Healthy", { exact: true })).toBeVisible();
  await expect(page.getByText("Connection check succeeded.")).toBeVisible();
  await page.setViewportSize({ width: 390, height: 844 });
  await expect(
    page.getByRole("button", { name: "Check now", exact: true }),
  ).toBeVisible();
  expect(
    await page.evaluate(
      () => document.documentElement.scrollWidth <= window.innerWidth,
    ),
  ).toBeTruthy();
});

test("failed health checks show safe diagnostics at desktop and mobile widths", async ({
  page,
  request,
}, testInfo) => {
  await write(request, "providers.put", {
    id: "health-diagnostics",
    base_url: "http://127.0.0.1:18764/v1",
    secret_ref: "env:UI_PROVIDER_KEY",
  });
  await write(request, "models.put", {
    id: "health-diagnostics-model",
    provider_id: "health-diagnostics",
    upstream_name: "health-test",
    description: "Keep this saved model description.",
    enabled: true,
    location: "cloud",
    capabilities: {
      context_limit: 8192,
      tools: false,
      images: false,
      structured_output: false,
    },
  });
  let recovered = false;
  let upstreamRequestId = "r".repeat(64);
  const health = () => ({
    state: recovered ? "healthy" : "isolated",
    last_success_at: recovered ? "2026-12-12T07:00:00Z" : null,
    last_failure_at: "2026-12-12T06:30:00Z",
    next_probe_at: recovered ? null : "2026-12-12T07:30:00Z",
  });
  await page.route("**/admin/v1/call/models.test", (route) =>
    route.fulfill({
      json: {
        ok: true,
        data: {
          ok: recovered,
          health: health(),
          persisted: true,
          ...(recovered
            ? {}
            : {
                error: { code: "upstream_error" },
                diagnostic: {
                  code: "upstream_permission",
                  message: "Provider denied access",
                  upstream_status: 403,
                  upstream_code: "permission_denied_error",
                  upstream_error: {
                    body: {
                      error: {
                        message:
                          'Your current subscription does not have access to Kimi Code right now. <img src="bad" onerror="alert(1)">',
                        type: "permission_denied_error",
                      },
                    },
                    truncated: false,
                    request_id: upstreamRequestId,
                  },
                },
              }),
        },
        meta: { operation_id: "safe-check-operation" },
      },
    }),
  );
  await page.route("**/admin/v1/call/models.get", async (route) => {
    const response = await route.fetch();
    const value = await response.json();
    value.data.resource.health = health();
    await route.fulfill({ response, json: value });
  });
  await page.setViewportSize({ width: 1440, height: 1000 });
  await page.goto("/dashboard/");
  await page.getByLabel("Settings credential").fill("ui-test-settings");
  await page
    .getByRole("button", { name: "Connect to instance", exact: true })
    .click();
  await page.getByRole("button", { name: "Models", exact: true }).click();
  await page
    .locator(".model-row")
    .filter({ hasText: "health-diagnostics-model" })
    .click();
  const description = page.getByLabel("Model description");
  await description.fill("Unsaved description stays here.");
  await page.getByRole("button", { name: "Check now", exact: true }).click();
  const error = page.locator(".health-details").getByRole("alert");
  await expect(error).toContainText(
    "Provider denied access. Check model permissions.",
  );
  await expect(error).toContainText("HTTP 403 · permission_denied_error");
  await expect(error).toContainText("safe-check-operation");
  await expect(error).toContainText(upstreamRequestId);
  await expect(error.locator("pre")).toContainText(
    "Your current subscription does not have access",
  );
  expect(
    JSON.parse((await error.locator("pre").textContent())!).error.message,
  ).toContain('<img src="bad" onerror="alert(1)">');
  await expect(error.locator("img, script")).toHaveCount(0);
  await expect(description).toHaveValue("Unsaved description stays here.");
  for (const idLength of [64, 128]) {
    upstreamRequestId = "r".repeat(idLength);
    await page.getByRole("button", { name: "Check now", exact: true }).click();
    const requestId = error.getByText(
      `Upstream request ID: ${upstreamRequestId}`,
    );
    await expect(requestId).toBeVisible();
    for (const viewport of [
      { width: 1440, height: 1000 },
      { width: 390, height: 844 },
      { width: 320, height: 740 },
    ]) {
      await page.setViewportSize(viewport);
      await error.scrollIntoViewIfNeeded();
      await expect(error.locator("pre")).toBeVisible();
      await page.screenshot({
        path: testInfo.outputPath(
          `health-diagnostic-${idLength}-${viewport.width}.png`,
        ),
        fullPage: true,
      });
      const dimensions = await requestId.evaluate((element) => ({
        content: element.scrollWidth,
        container: element.clientWidth,
        page: document.documentElement.scrollWidth,
        viewport: window.innerWidth,
      }));
      expect(dimensions.content).toBeLessThanOrEqual(dimensions.container);
      expect(dimensions.page).toBeLessThanOrEqual(dimensions.viewport);
    }
  }
  recovered = true;
  await page.getByRole("button", { name: "Check now", exact: true }).click();
  await expect(error).toHaveCount(0);
  await expect(
    page.getByText("Connection check succeeded.", { exact: true }),
  ).toBeVisible();
  await expect(description).toHaveValue("Unsaved description stays here.");
});
