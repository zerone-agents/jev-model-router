import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import { ModelEditor, ProviderDetails } from "./editors";
import type { Client } from "./api";

it("selects openai_responses protocol via ChoicePicker, saves via providers.put, and reads back", async () => {
  let storedProtocol = "openai";
  let version = 3;
  const calls: { cap: string; body: unknown }[] = [];
  const client = {
    call: vi.fn(async (cap: string, body: Record<string, unknown>) => {
      calls.push({ cap, body });
      if (cap === "providers.get") {
        return {
          ok: true,
          warnings: [],
          meta: { operation_id: "op-read", timestamp: "", schema_version: "1" },
          data: {
            version,
            resource: {
              id: "p1",
              base_url: "https://api.example.com/v1",
              protocol: storedProtocol,
              secret_ref: "env:KEY",
            },
            endpoint:
              storedProtocol === "openai_responses"
                ? "https://api.example.com/v1/responses"
                : "https://api.example.com/v1/chat/completions",
            api_key_masked: "sk-1***",
          },
        };
      }
      if (cap === "providers.put") {
        const inp = body.input as { protocol: string };
        storedProtocol = inp.protocol;
        version += 1;
        return {
          ok: true,
          warnings: [],
          meta: { operation_id: "op-write", timestamp: "", schema_version: "1" },
          data: { version, resource: inp },
        };
      }
      throw new Error(`unexpected cap ${cap}`);
    }),
  } as unknown as Client;

  render(
    <ProviderDetails
      client={client}
      lang="en"
      providerId="p1"
      canEdit={true}
      onError={() => {}}
    />,
  );

  const trigger = await screen.findByRole("button", {
    name: "Provider protocol",
  });
  expect(trigger.textContent).toContain("openai");

  fireEvent.click(trigger);
  const option = await screen.findByRole("menuitemradio", {
    name: /openai_responses/,
  });
  fireEvent.click(option);

  await waitFor(() => {
    const put = calls.find((c) => c.cap === "providers.put");
    expect(put).toBeTruthy();
    const body = put!.body as {
      expected_version: number;
      idempotency_key: string;
      input: { id: string; protocol: string; secret_ref: string };
    };
    expect(body.expected_version).toBe(3);
    expect(typeof body.idempotency_key).toBe("string");
    expect(body.input.protocol).toBe("openai_responses");
    expect(body.input.secret_ref).toBe("env:KEY");
  });

  await waitFor(() => {
    expect(screen.getByText(/\/v1\/responses/)).toBeTruthy();
  });
});

it("keeps protocol read-only when models.put is granted without providers.put", async () => {
  const client = {
    call: vi.fn(async (cap: string) => {
      if (cap === "models.get") {
        return {
          ok: true,
          warnings: [],
          meta: { operation_id: "op-m", timestamp: "", schema_version: "1" },
          data: {
            version: 1,
            resource: {
              id: "m1",
              provider_id: "p1",
              upstream_name: "u1",
              description: "desc",
              location: "cloud",
              enabled: true,
              capabilities: {
                context_limit: 128000,
                tools: true,
                images: false,
                structured_output: false,
              },
            },
          },
        };
      }
      if (cap === "providers.get") {
        return {
          ok: true,
          warnings: [],
          meta: { operation_id: "op-p", timestamp: "", schema_version: "1" },
          data: {
            version: 1,
            resource: {
              id: "p1",
              base_url: "https://api.example.com/v1",
              protocol: "openai",
              secret_ref: "env:KEY",
            },
            endpoint: "https://api.example.com/v1/chat/completions",
            api_key_masked: "sk-1***",
          },
        };
      }
      throw new Error(`unexpected ${cap}`);
    }),
  } as unknown as Client;

  render(
    <ModelEditor
      client={client}
      lang="en"
      id="m1"
      canEdit={true}
      canEditProvider={false}
      canReadProvider={true}
      canTest={false}
      onDirty={() => {}}
      onError={() => {}}
    />,
  );

  await screen.findByText(/OpenAI Chat \(openai\)/);
  expect(
    screen.queryByRole("button", { name: "Provider protocol" }),
  ).toBeNull();
});

it("syncs expected_version across protocol -> description and description -> protocol while preserving drafts", async () => {
  const makeClient = () => {
    let version = 10;
    let protocol = "openai";
    let description = "initial desc";
    const writes: { cap: string; expected: number }[] = [];
    const client = {
      call: vi.fn(async (cap: string, body: Record<string, unknown>) => {
        if (cap === "models.get") {
          return {
            ok: true,
            warnings: [],
            meta: { operation_id: "op-m", timestamp: "", schema_version: "1" },
            data: {
              version,
              resource: {
                id: "m1",
                provider_id: "p1",
                upstream_name: "u1",
                description,
                location: "cloud",
                enabled: true,
                capabilities: {
                  context_limit: 128000,
                  tools: true,
                  images: false,
                  structured_output: false,
                },
              },
            },
          };
        }
        if (cap === "providers.get") {
          return {
            ok: true,
            warnings: [],
            meta: { operation_id: "op-p", timestamp: "", schema_version: "1" },
            data: {
              version,
              resource: {
                id: "p1",
                base_url: "https://api.example.com/v1",
                protocol,
                secret_ref: "env:KEY",
              },
              endpoint: "https://api.example.com/v1/chat/completions",
              api_key_masked: "sk-1***",
            },
          };
        }
        if (cap === "providers.put") {
          writes.push({ cap, expected: body.expected_version as number });
          protocol = (body.input as { protocol: string }).protocol;
          version += 1;
          return {
            ok: true,
            warnings: [],
            meta: { operation_id: "op-wp", timestamp: "", schema_version: "1" },
            data: { version, resource: body.input },
          };
        }
        if (cap === "models.put") {
          writes.push({ cap, expected: body.expected_version as number });
          description = (body.input as { description: string }).description;
          version += 1;
          return {
            ok: true,
            warnings: [],
            meta: { operation_id: "op-wm", timestamp: "", schema_version: "1" },
            data: { version, resource: body.input },
          };
        }
        throw new Error(`unexpected ${cap}`);
      }),
    } as unknown as Client;
    return { client, writes };
  };

  // Order A: protocol -> description (preserving unsaved description draft)
  const a = makeClient();
  const r1 = render(
    <ModelEditor
      client={a.client}
      lang="en"
      id="m1"
      canEdit={true}
      canEditProvider={true}
      canReadProvider={true}
      canTest={false}
      onDirty={() => {}}
      onError={() => {}}
    />,
  );
  const textareaA = (await screen.findByRole("textbox")) as HTMLTextAreaElement;
  fireEvent.change(textareaA, { target: { value: "unsaved draft" } });

  fireEvent.click(await screen.findByRole("button", { name: "Provider protocol" }));
  fireEvent.click(await screen.findByRole("menuitemradio", { name: /openai_responses/ }));
  await waitFor(() => expect(a.writes).toEqual([{ cap: "providers.put", expected: 10 }]));
  expect(textareaA.value).toBe("unsaved draft");

  fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
  await waitFor(() =>
    expect(a.writes).toEqual([
      { cap: "providers.put", expected: 10 },
      { cap: "models.put", expected: 11 },
    ]),
  );
  r1.unmount();

  // Order B: description -> protocol
  const b = makeClient();
  render(
    <ModelEditor
      client={b.client}
      lang="en"
      id="m1"
      canEdit={true}
      canEditProvider={true}
      canReadProvider={true}
      canTest={false}
      onDirty={() => {}}
      onError={() => {}}
    />,
  );
  const textareaB = (await screen.findByRole("textbox")) as HTMLTextAreaElement;
  fireEvent.change(textareaB, { target: { value: "desc first" } });
  fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
  await waitFor(() => expect(b.writes).toEqual([{ cap: "models.put", expected: 10 }]));

  fireEvent.click(await screen.findByRole("button", { name: "Provider protocol" }));
  fireEvent.click(await screen.findByRole("menuitemradio", { name: /anthropic/ }));
  await waitFor(() =>
    expect(b.writes).toEqual([
      { cap: "models.put", expected: 10 },
      { cap: "providers.put", expected: 11 },
    ]),
  );
});

it("does not advance stale provider snapshot version when external advance base does not match", async () => {
  const writes: { expected: number; base_url: string }[] = [];
  const client = {
    call: vi.fn(async (cap: string, body: Record<string, unknown>) => {
      if (cap === "providers.get") {
        return {
          ok: true,
          warnings: [],
          meta: { operation_id: "op-p", timestamp: "", schema_version: "1" },
          data: {
            version: 3,
            resource: {
              id: "p1",
              base_url: "https://old.example.com/v1",
              protocol: "openai",
              secret_ref: "env:KEY",
            },
            endpoint: "https://old.example.com/v1/chat/completions",
            api_key_masked: "sk-1***",
          },
        };
      }
      if (cap === "providers.put") {
        writes.push({
          expected: body.expected_version as number,
          base_url: (body.input as { base_url: string }).base_url,
        });
        return {
          ok: true,
          warnings: [],
          meta: { operation_id: "op-wp", timestamp: "", schema_version: "1" },
          data: { version: 4, resource: body.input },
        };
      }
      throw new Error(`unexpected ${cap}`);
    }),
  } as unknown as Client;

  render(
    <ProviderDetails
      client={client}
      lang="en"
      providerId="p1"
      canEdit={true}
      advance={{ from: 10, to: 11 }}
      onError={() => {}}
    />,
  );

  fireEvent.click(
    await screen.findByRole("button", { name: "Provider protocol" }),
  );
  fireEvent.click(
    await screen.findByRole("menuitemradio", { name: /openai_responses/ }),
  );
  await waitFor(() =>
    expect(writes).toEqual([
      { expected: 3, base_url: "https://old.example.com/v1" },
    ]),
  );
});
