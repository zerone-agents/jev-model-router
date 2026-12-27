import assert from "node:assert/strict";
import { createRequire } from "node:module";
import path from "node:path";

const require = createRequire(
  path.join(process.env.JEV_TEST_OPENAI_SDK_ROOT || process.cwd(), "package.json"),
);
const OpenAI = require("openai").default || require("openai");

const baseURL = process.env.JEV_BASE_URL;
const apiKey = process.env.JEV_API_KEY || "test-inference";
const respModel = process.env.JEV_RESP_MODEL || "resp-m";
const chatModel = process.env.JEV_CHAT_MODEL || "chat-m";

const client = new OpenAI({ baseURL, apiKey, maxRetries: 0 });

// 1. Native Responses passthrough regression (JSON + SSE + multi-turn tool call replay)
const nativeResp = await client.responses.create({
  model: respModel,
  input: "native hello",
});
assert.equal(nativeResp.model, respModel);
assert.match(JSON.stringify(nativeResp.output), /native-ok/);

const nativeStream = await client.responses.create({
  model: respModel,
  input: "native stream",
  stream: true,
});
let nativeStreamText = "";
let nativeStreamDone = false;
for await (const ev of nativeStream) {
  if (ev.type === "response.output_text.delta") nativeStreamText += ev.delta;
  if (ev.type === "response.completed") nativeStreamDone = true;
}
assert.equal(nativeStreamText, "native-sse-ok");
assert.equal(nativeStreamDone, true);

const nativeToolTurn1 = await client.responses.create({
  model: respModel,
  input: "native tool call",
  tools: [
    {
      type: "function",
      name: "nat_tool",
      strict: false,
      parameters: { type: "object", properties: { k: { type: "string" } } },
    },
  ],
});
assert.equal(nativeToolTurn1.model, respModel);
const natFc = nativeToolTurn1.output.find((item) => item.type === "function_call");
assert.ok(natFc && natFc.call_id === "call_nat_1");

const nativeToolTurn2 = await client.responses.create({
  model: respModel,
  input: [
    { role: "user", content: "native tool call" },
    ...nativeToolTurn1.output,
    { type: "function_call_output", call_id: natFc.call_id, output: "nat-result" },
  ],
  tools: [
    {
      type: "function",
      name: "nat_tool",
      strict: false,
      parameters: { type: "object", properties: { k: { type: "string" } } },
    },
  ],
});
assert.equal(nativeToolTurn2.model, respModel);
assert.match(JSON.stringify(nativeToolTurn2.output), /native-replayed-ok/);

// 2. Responses -> Chat JSON with tool call + multi-turn replay containing historical message.id
const first = await client.responses.create({
  model: chatModel,
  input: "call tool_1",
  tools: [
    {
      type: "function",
      name: "tool_1",
      strict: false,
      parameters: { type: "object", properties: { q: { type: "string" } } },
    },
  ],
});
assert.equal(first.model, chatModel);
assert.ok(Array.isArray(first.output) && first.output.length >= 2);
const fc = first.output.find((item) => item.type === "function_call");
assert.ok(fc && fc.call_id === "call_1");

const second = await client.responses.create({
  model: chatModel,
  input: [
    { role: "user", content: "call tool_1" },
    ...first.output,
    { type: "function_call_output", call_id: fc.call_id, output: "ok" },
  ],
  tools: [
    {
      type: "function",
      name: "tool_1",
      strict: false,
      parameters: { type: "object", properties: { q: { type: "string" } } },
    },
  ],
});
assert.equal(second.model, chatModel);
assert.match(JSON.stringify(second.output), /replayed-ok/);

// 3. Forward SSE: Responses stream -> Chat upstream
const respStream = await client.responses.create({
  model: chatModel,
  input: "stream hello",
  stream: true,
});
let streamedText = "";
let sawCompleted = false;
for await (const ev of respStream) {
  if (ev.type === "response.output_text.delta") streamedText += ev.delta;
  if (ev.type === "response.completed") sawCompleted = true;
}
assert.equal(streamedText, "fwd-sse-ok");
assert.equal(sawCompleted, true);

// 4. Reverse JSON multi-turn: Chat -> openai_responses tool replay
const chatFirst = await client.chat.completions.create({
  model: respModel,
  messages: [{ role: "user", content: "reverse call" }],
  tools: [
    {
      type: "function",
      function: {
        name: "tool_1",
        parameters: { type: "object", properties: { x: { type: "string" } } },
      },
    },
  ],
});
assert.equal(chatFirst.model, respModel);
const tc0 = chatFirst.choices[0].message.tool_calls?.[0];
assert.ok(tc0 && tc0.id === "call_rev_1");

const chatSecond = await client.chat.completions.create({
  model: respModel,
  messages: [
    { role: "user", content: "reverse call" },
    chatFirst.choices[0].message,
    { role: "tool", tool_call_id: tc0.id, content: "rev-ok" },
  ],
  tools: [
    {
      type: "function",
      function: {
        name: "tool_1",
        parameters: { type: "object", properties: { x: { type: "string" } } },
      },
    },
  ],
});
assert.equal(chatSecond.model, respModel);
assert.equal(chatSecond.choices[0].message.content, "rev-replayed-ok");

// 5. Chat -> Responses SSE with truncated arguments.delta reconciled from done/completed
const chatStream = await client.chat.completions.create({
  model: respModel,
  stream: true,
  messages: [{ role: "user", content: "reconcile args" }],
});
let accArgs = "";
let callId = "";
let finishReason = "";
for await (const chunk of chatStream) {
  const choice = chunk.choices?.[0];
  if (!choice) continue;
  if (choice.finish_reason) finishReason = choice.finish_reason;
  for (const tc of choice.delta?.tool_calls ?? []) {
    if (tc.id) callId = tc.id;
    if (tc.function?.arguments) accArgs += tc.function.arguments;
  }
}
assert.equal(callId, "call_1");
assert.equal(accArgs, "{}");
assert.equal(finishReason, "tool_calls");

console.log("OPENAI_SDK_OK");
