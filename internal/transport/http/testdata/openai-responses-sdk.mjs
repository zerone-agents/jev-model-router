import OpenAI from "openai";
import assert from "node:assert/strict";

const baseURL = process.env.JEV_BASE_URL;
const apiKey = process.env.JEV_API_KEY || "test-inference";
const respModel = process.env.JEV_RESP_MODEL || "resp-m";
const chatModel = process.env.JEV_CHAT_MODEL || "chat-m";

const client = new OpenAI({ baseURL, apiKey, maxRetries: 0 });

// 1. Responses -> Chat JSON with tool call + multi-turn replay containing historical message.id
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

// 2. Chat -> Responses SSE with truncated arguments.delta reconciled from done/completed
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
