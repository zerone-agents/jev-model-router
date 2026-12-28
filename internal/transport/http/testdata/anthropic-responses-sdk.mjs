import assert from "node:assert/strict";
import { createRequire } from "node:module";
import path from "node:path";

const require = createRequire(
  path.join(process.env.JEV_TEST_ANTHROPIC_SDK_ROOT || process.cwd(), "package.json"),
);
const Anthropic = require("@anthropic-ai/sdk").default || require("@anthropic-ai/sdk");

const baseURL = process.env.JEV_BASE_URL;
const apiKey = process.env.JEV_API_KEY || "test-inference";
const model = process.env.JEV_RESP_MODEL || "resp-m";

const client = new Anthropic({
  baseURL,
  apiKey,
  maxRetries: 0,
  defaultHeaders: { "anthropic-version": "2023-06-01" },
});
const tools = [
  {
    name: "weather",
    input_schema: { type: "object", properties: { city: { type: "string" } } },
  },
];

// 1. JSON multi-turn: text + tool_use, then replay content verbatim + tool_result
const json1 = await client.messages.create({
  model,
  max_tokens: 128,
  messages: [{ role: "user", content: "json weather" }],
  tools,
});
assert.equal(json1.model, model);
assert.equal(json1.stop_reason, "tool_use");
assert.equal(json1.usage.input_tokens, 15);
assert.equal(json1.usage.cache_read_input_tokens, 40);
assert.equal(json1.content.length, 2);
const tu1 = json1.content.find((b) => b.type === "tool_use");
assert.ok(tu1 && tu1.id === "call_json_1");
assert.deepEqual(tu1.input, { city: "Tokyo" });

const json2 = await client.messages.create({
  model,
  max_tokens: 128,
  messages: [
    { role: "user", content: "json weather" },
    { role: "assistant", content: json1.content },
    { role: "user", content: [{ type: "tool_result", tool_use_id: tu1.id, content: "json-res" }] },
  ],
  tools,
});
assert.equal(json2.model, model);
assert.equal(json2.stop_reason, "end_turn");
assert.equal(json2.content[0].text, "sdk-json-replayed-ok");

// 2. SSE multi-turn: text + tool_use, then replay content verbatim + tool_result
const stream1 = client.messages.stream({
  model,
  max_tokens: 128,
  messages: [{ role: "user", content: "sse weather" }],
  tools,
});
const sseMsg1 = await stream1.finalMessage();
assert.equal(sseMsg1.model, model);
assert.equal(sseMsg1.stop_reason, "tool_use");
assert.equal(sseMsg1.usage.input_tokens, 15);
assert.equal(sseMsg1.usage.cache_read_input_tokens, 40);
assert.equal(sseMsg1.content.length, 2);
const tuSse = sseMsg1.content.find((b) => b.type === "tool_use");
assert.ok(tuSse && tuSse.id === "call_sse_1");
assert.deepEqual(tuSse.input, { city: "Tokyo" });

const stream2 = client.messages.stream({
  model,
  max_tokens: 128,
  messages: [
    { role: "user", content: "sse weather" },
    { role: "assistant", content: sseMsg1.content },
    { role: "user", content: [{ type: "tool_result", tool_use_id: tuSse.id, content: "sse-res" }] },
  ],
  tools,
});
const sseMsg2 = await stream2.finalMessage();
assert.equal(sseMsg2.model, model);
assert.equal(sseMsg2.stop_reason, "end_turn");
assert.equal(sseMsg2.content[0].text, "sdk-sse-replayed-ok");

console.log("ANTHROPIC_SDK_OK");
