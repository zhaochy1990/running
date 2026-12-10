import assert from "node:assert/strict";
import { createServer } from "node:http";
import test from "node:test";
import { createCoachCatalog, type DataProvider } from "@stride/coach-agent";
import { createRegisteredMcpTools, mcpSchemaDigest } from "../src/coach/registeredMcp.js";

const descriptor = {
  name: "course",
  inputSchema: { type: "object" as const, properties: { city: { type: "string" } }, required: ["city"], additionalProperties: false },
  outputSchema: { type: "object" as const, properties: { matches: { type: "integer" } }, required: ["matches"] },
};

test("a registered MCP tool uses streamable HTTP, validates output and detects contract changes", async (t) => {
  let input: unknown;
  let changeSchema = false;
  let readOnly = true;
  let badOutput = false;
  let calls = 0;
  const server = createServer(async (req, res) => {
    if (req.method === "GET" || req.method === "DELETE") {
      res.writeHead(405).end();
      return;
    }
    const data: Buffer[] = [];
    for await (const chunk of req) data.push(chunk);
    const request = JSON.parse(Buffer.concat(data).toString("utf-8"));
    if (request.method === "notifications/initialized") {
      res.writeHead(202).end();
      return;
    }
    let result: unknown;
    if (request.method === "initialize") {
      result = { protocolVersion: request.params.protocolVersion, capabilities: { tools: {} }, serverInfo: { name: "fixture", version: "1" } };
    } else if (request.method === "tools/list") {
      const found = changeSchema ? { ...descriptor, outputSchema: { type: "object" } } : descriptor;
      result = { tools: [{ ...found, annotations: { readOnlyHint: readOnly, destructiveHint: !readOnly } }] };
    } else {
      calls++;
      input = request.params.arguments;
      result = { content: [], structuredContent: { matches: badOutput ? "invalid" : req.url === "/mcp-v2" ? 2 : 1 } };
    }
    const block = JSON.stringify({ jsonrpc: "2.0", id: request.id, result });
    res.writeHead(200, { "Content-Type": "text/event-stream" }).end(`event: message\ndata: ${block}\n\n`);
  });
  await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", resolve));
  t.after(() => new Promise<void>((resolve) => server.close(() => resolve())));
  const address = server.address();
  assert.ok(address && typeof address !== "string");
  const prior = process.env.COACH_MCP_TOOLS;
  const priorMode = process.env.COACH_SKILLS_TRIAL_ENV;
  t.after(() => {
    if (prior === undefined) delete process.env.COACH_MCP_TOOLS;
    else process.env.COACH_MCP_TOOLS = prior;
    if (priorMode === undefined) delete process.env.COACH_SKILLS_TRIAL_ENV;
    else process.env.COACH_SKILLS_TRIAL_ENV = priorMode;
  });
  process.env.COACH_SKILLS_TRIAL_ENV = "isolated";
  const registration = {
    id: "mcp_course", name: "course", owner: "Fixture", scope: "public", effect: "read", url: `http://127.0.0.1:${address.port}/mcp`,
    schema_sha256: mcpSchemaDigest(descriptor), input_schema: descriptor.inputSchema, output_schema: descriptor.outputSchema,
  };
  process.env.COACH_MCP_TOOLS = JSON.stringify([registration, { ...registration, url: registration.url + "-v2" }]);
  const tools = createRegisteredMcpTools();
  const [registered, latest] = tools;
  assert.ok(registered);
  assert.ok(latest);
  assert.notEqual(registered.version, latest.version);
  assert.equal(registered.source, "mcp");
  const result = await registered.tool.invoke({ city: "上海" });
  assert.deepEqual(result, { matches: 1 });
  assert.deepEqual(input, { city: "上海" });
  const otherRunner = await registered.tool.invoke({ city: "上海" }, { context: { userId: "runner-b" } });
  assert.deepEqual(otherRunner, result);
  assert.deepEqual(input, { city: "上海" });
  const catalog = createCoachCatalog({} as DataProvider, tools);
  const context = { user_id: "runner-b", as_of: "2026-12-10" };
  assert.deepEqual(await catalog.trial(registration.id, registered.version, { city: "上海" }, context), { matches: 1 });
  assert.deepEqual(await catalog.trial(registration.id, latest.version, { city: "上海" }, context), { matches: 2 });
  await assert.rejects(registered.tool.invoke({ city: "上海", user_id: "runner-a" }, { context: { userId: "runner-b" } }));
  readOnly = false;
  await assert.rejects(registered.tool.invoke({ city: "上海" }), /read-only behavior/);
  assert.equal(createRegisteredMcpTools().length, 2);
  readOnly = true;
  badOutput = true;
  await assert.rejects(registered.tool.invoke({ city: "上海" }));
  changeSchema = true;
  await assert.rejects(registered.tool.invoke({ city: "上海" }), /schema does not match/);
  assert.equal(calls, 5);
  delete process.env.COACH_SKILLS_TRIAL_ENV;
  assert.throws(() => createRegisteredMcpTools(), /approved HTTPS URL/);
});
