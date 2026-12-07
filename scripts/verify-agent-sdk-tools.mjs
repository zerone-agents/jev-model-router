// Opt-in published-SDK acceptance against a local Router and synthetic upstream.
import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import { resolve } from "node:path";
import { pathToFileURL } from "node:url";

const [sdk, baseURL, cwd] = process.argv.slice(2);
const pkg = JSON.parse(await readFile(resolve(sdk, "package.json"), "utf8"));
const { createAgent } = await import(pathToFileURL(resolve(sdk, "dist/index.js")));
const target = baseURL + "/chat/completions";
const requests = [];
const responses = [];
const observed = [];
const executed = [];
const controller = new AbortController();
const timeout = setTimeout(() => controller.abort(), 20000);
const originalFetch = globalThis.fetch;
globalThis.fetch = async (input, init = {}) => {
  const url = typeof input === "string" ? input : input instanceof URL ? input.href : input.url;
  assert.equal(url, target, "acceptance must not call any external endpoint");
  if (requests.length >= 2) {
    controller.abort();
    throw new Error("Unexpected third model request");
  }
  const body = JSON.parse(init.body);
  assert.equal(body.model, "external");
  assert.equal(body.stream, true);
  assert.equal(body.chat_template_kwargs?.enable_thinking, true);
  assert.equal(body.reasoning_effort, "high");
  requests.push(body);
  const response = await originalFetch(input, init);
  assert.equal(response.status, 200);
  observed.push(response.clone().text().then((text) => responses.push(text)));
  return response;
};
const tool = {
  name: "WebSearch",
  description: "Read a synthetic test fixture, with no external side effects.",
  inputSchema: {
    type: "object",
    properties: { query: { type: "string", enum: ["alpha", "beta"] } },
    required: ["query"],
  },
  isReadOnly: () => true,
  isConcurrencySafe: () => true,
  async call(input, context) {
    assert.ok(["alpha", "beta"].includes(input.query));
    executed.push({ id: context.toolUseId, query: input.query });
    return {
      type: "tool_result",
      tool_use_id: context.toolUseId,
      content: input.query === "alpha" ? "ALPHA_17" : "BETA_29",
    };
  },
};
const quiet = { debug() {}, trace() {}, warn() {}, error() {}, child() { return this; } };
let agent;
const events = [];
try {
  agent = createAgent({
    model: "external", apiType: "openai-completions", apiKey: "local-test", baseURL,
    maxTokens: 1024, thinking: { type: "enabled" }, effort: "high", includePartialMessages: true,
    abortController: controller, abortSignal: controller.signal,
    cwd, persistSession: false, enableFileRevert: false, settingSources: [], mcpServers: {},
    customTools: [tool], logger: quiet,
    agent: {
      description: "Parallel tool continuation regression",
      prompt: "Use the requested fixture tools, then return their results.",
      maxTurns: 3, capabilities: { allowedTools: ["WebSearch"], skills: [] },
    },
  });
  for await (const event of agent.query("Call WebSearch for alpha and beta in the same turn, then output ALPHA_17 BETA_29.")) {
    if (event.type === "assistant" || event.type === "result") events.push(event);
  }
} finally {
  clearTimeout(timeout);
  await agent?.close();
  await Promise.all(observed);
  globalThis.fetch = originalFetch;
}
assert.equal(requests.length, 2);
assert.equal(responses.length, 2);
for (const response of responses) {
  assert.ok(response.includes("data: [DONE]"));
  assert.ok(!response.includes('"error"'));
}
assert.deepEqual(executed.sort((a, b) => a.query.localeCompare(b.query)), [
  { id: "call-a", query: "alpha" }, { id: "call-b", query: "beta" },
]);
const assistant = requests[1].messages.find((message) => message.role === "assistant" && message.tool_calls);
assert.deepEqual(assistant.tool_calls.map((call) => ({ id: call.id, name: call.function.name, input: JSON.parse(call.function.arguments) })), [
  { id: "call-a", name: "WebSearch", input: { query: "alpha" } },
  { id: "call-b", name: "WebSearch", input: { query: "beta" } },
]);
assert.equal(assistant.tool_calls[0].extra_content.google.thought_signature, "synthetic-parallel-signature");
assert.equal(assistant.tool_calls[1].extra_content, undefined);
const start = requests[1].messages.indexOf(assistant);
assert.deepEqual(requests[1].messages.slice(start + 1).map((message) => ({ role: message.role, id: message.tool_call_id, content: message.content })), [
  { role: "tool", id: "call-a", content: "ALPHA_17" },
  { role: "tool", id: "call-b", content: "BETA_29" },
]);
const result = events.find((event) => event.type === "result");
assert.equal(result.subtype, "success");
assert.equal(result.is_error, false);
const final = events.filter((event) => event.type === "assistant").at(-1);
assert.equal(final.message.content.filter((block) => block.type === "text").map((block) => block.text).join(""), "ALPHA_17 BETA_29");
console.log(`agent-sdk ${pkg.version}: two streaming thinking/high turns, two tool executions, signature identity and history passed`);
