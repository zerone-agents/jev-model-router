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
const anthModel = process.env.JEV_ANTH_MODEL || "anth-m";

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

// 6. P2 PR-1 Path A: Responses -> Anthropic JSON (text + tool call, then replay output + tool result)
const anthToolDef = [
  {
    type: "function",
    name: "anth_tool",
    strict: false,
    parameters: { type: "object", properties: { city: { type: "string" } } },
  },
];
const anthJson1 = await client.responses.create({
  model: anthModel,
  input: "anth json weather",
  tools: anthToolDef,
});
assert.equal(anthJson1.model, anthModel);
assert.equal(anthJson1.usage.input_tokens, 55);
assert.equal(anthJson1.usage.input_tokens_details.cached_tokens, 40);
assert.ok(Array.isArray(anthJson1.output) && anthJson1.output.length === 2);
const anthJsonFc = anthJson1.output.find((item) => item.type === "function_call");
assert.ok(anthJsonFc && anthJsonFc.call_id === "tu_anth_1");
assert.match(JSON.stringify(anthJson1.output), /calling-json/);

const anthJson2 = await client.responses.create({
  model: anthModel,
  input: [
    { role: "user", content: "anth json weather" },
    ...anthJson1.output,
    { type: "function_call_output", call_id: anthJsonFc.call_id, output: "anth-res" },
  ],
  tools: anthToolDef,
});
assert.equal(anthJson2.model, anthModel);
assert.match(JSON.stringify(anthJson2.output), /anth-replayed-ok/);

// 7. P2 PR-1 Path A: Responses -> Anthropic SSE (text + tool call, then replay output + tool result)
const anthStream1 = await client.responses.create({
  model: anthModel,
  input: "anth sse weather",
  tools: anthToolDef,
  stream: true,
});
let anthSseText1 = "";
let anthSseCompleted1 = null;
for await (const ev of anthStream1) {
  if (ev.type === "response.output_text.delta") anthSseText1 += ev.delta;
  if (ev.type === "response.completed") anthSseCompleted1 = ev.response;
}
assert.equal(anthSseText1, "calling-sse ");
assert.ok(anthSseCompleted1 && anthSseCompleted1.model === anthModel);
assert.equal(anthSseCompleted1.usage.input_tokens, 55);
assert.equal(anthSseCompleted1.usage.input_tokens_details.cached_tokens, 40);
assert.equal(anthSseCompleted1.output.length, 2);
const anthSseFc = anthSseCompleted1.output.find((item) => item.type === "function_call");
assert.ok(anthSseFc && anthSseFc.call_id === "tu_anth_sse_1");
assert.equal(anthSseFc.arguments, '{"city":"Tokyo"}');

const anthStream2 = await client.responses.create({
  model: anthModel,
  input: [
    { role: "user", content: "anth sse weather" },
    ...anthSseCompleted1.output,
    { type: "function_call_output", call_id: anthSseFc.call_id, output: "anth-sse-res" },
  ],
  tools: anthToolDef,
  stream: true,
});
let anthSseText2 = "";
let anthSseDone2 = false;
for await (const ev of anthStream2) {
  if (ev.type === "response.output_text.delta") anthSseText2 += ev.delta;
  if (ev.type === "response.completed") anthSseDone2 = true;
}
assert.equal(anthSseText2, "anth-sse-replayed-ok");
assert.equal(anthSseDone2, true);

// 7. Responses -> Chat reasoning_content Option A (JSON + replay + SSE)
const rsTurn1 = await client.responses.create({
  model: chatModel,
  input: "reasoning json",
  tools: [
    {
      type: "function",
      name: "tool_1",
      strict: false,
      parameters: { type: "object", properties: { q: { type: "string" } } },
    },
  ],
});
assert.equal(rsTurn1.model, chatModel);
const rsItem = rsTurn1.output.find((item) => item.type === "reasoning");
assert.ok(rsItem && rsItem.id.startsWith("rs_"));
assert.equal(rsItem.summary?.[0]?.text, "plan-json");
const rsFc = rsTurn1.output.find((item) => item.type === "function_call");
assert.ok(rsFc && rsFc.call_id === "call_rs_1");

const rsTurn2 = await client.responses.create({
  model: chatModel,
  input: [
    { role: "user", content: "reasoning json" },
    ...rsTurn1.output,
    { type: "function_call_output", call_id: rsFc.call_id, output: "rs-ok" },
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
assert.equal(rsTurn2.model, chatModel);
assert.match(JSON.stringify(rsTurn2.output), /rs-replayed-ok/);

const rsStream = await client.responses.create({
  model: chatModel,
  input: "reasoning stream",
  stream: true,
});
let rsDelta = "";
let rsText = "";
let rsCompleted = null;
for await (const ev of rsStream) {
  if (ev.type === "response.reasoning_summary_text.delta") rsDelta += ev.delta;
  if (ev.type === "response.output_text.delta") rsText += ev.delta;
  if (ev.type === "response.completed") rsCompleted = ev.response;
}
assert.equal(rsDelta, "think-1 think-2");
assert.equal(rsText, "rs-sse-ok");
assert.ok(rsCompleted && rsCompleted.output?.[0]?.type === "reasoning");
assert.equal(rsCompleted.output[0].summary?.[0]?.text, "think-1 think-2");

// 8. Late reasoning_content after text fails closed instead of silently dropping on replay
let sawLateCompleted = false;
await assert.rejects(
  async () => {
    const lateStream = await client.responses.create({
      model: chatModel,
      input: "late reasoning stream",
      stream: true,
    });
    for await (const ev of lateStream) {
      if (ev.type === "response.completed") {
        sawLateCompleted = true;
      }
    }
  },
  (err) => err?.code === "upstream_error",
);
assert.equal(sawLateCompleted, false);

await assert.rejects(
  () =>
    client.responses.create({
      model: chatModel,
      input: [
        { role: "user", content: "hi" },
        { id: "rs_1", type: "reasoning", status: "completed", summary: [{ type: "summary_text", text: "think" }] },
        { id: "msg_1", type: "message", role: "assistant", status: "completed", content: [{ type: "output_text", text: "text" }] },
        { id: "rs_2", type: "reasoning", status: "completed", summary: [{ type: "summary_text", text: "LATE" }] },
        { role: "user", content: "next" },
      ],
    }),
  (err) => err?.status === 422,
);

console.log("OPENAI_SDK_OK");
