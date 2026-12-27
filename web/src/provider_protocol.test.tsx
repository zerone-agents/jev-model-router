import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import { ProviderDetails } from "./editors";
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
