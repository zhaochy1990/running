import { createHash } from "node:crypto";
import { Client } from "@modelcontextprotocol/sdk/client/index.js";
import { StreamableHTTPClientTransport } from "@modelcontextprotocol/sdk/client/streamableHttp.js";
import { defineCoachTool, type RegisteredCoachTool } from "@stride/coach-agent";
import * as z from "zod/v4";

const requestTimeoutMs = 12_000;
const registration = z
  .object({
    id: z.string().regex(/^mcp_[a-z][a-z0-9_]{0,58}$/),
    url: z.url(),
    name: z.string().min(1).max(128),
    owner: z.string().trim().min(1).max(128),
    scope: z.literal("public"),
    effect: z.literal("read"),
    token_env: z
      .string()
      .regex(/^COACH_MCP_PUBLIC_[A-Z0-9_]+_TOKEN$/)
      .optional(),
    schema_sha256: z.string().regex(/^[0-9a-f]{64}$/),
    input_schema: z.object({ type: z.literal("object") }).passthrough(),
    output_schema: z.object({ type: z.literal("object") }).passthrough(),
  })
  .strict();

type Registration = z.infer<typeof registration>;
type RemoteTool = Awaited<ReturnType<Client["listTools"]>>["tools"][number];

function stableJSON(value: unknown): string {
  if (Array.isArray(value)) return `[${value.map(stableJSON).join(",")}]`;
  if (value === null || typeof value !== "object") return JSON.stringify(value);
  return `{${Object.entries(value)
    .sort(([left], [right]) => left.localeCompare(right))
    .map(([key, item]) => `${JSON.stringify(key)}:${stableJSON(item)}`)
    .join(",")}}`;
}

export function mcpSchemaDigest(tool: Pick<RemoteTool, "inputSchema" | "outputSchema">): string {
  return createHash("sha256")
    .update(stableJSON([tool.inputSchema, tool.outputSchema ?? null]))
    .digest("hex");
}

function connectionOptions(entry: Registration): { url: URL; headers: Headers } {
  const url = new URL(entry.url);
  const loopback = ["127.0.0.1", "[::1]", "localhost"].includes(url.hostname);
  const isolated = process.env.COACH_SKILLS_TRIAL_ENV === "isolated";
  if (url.username || url.password || url.search || url.hash || (url.protocol !== "https:" && !(loopback && isolated && url.protocol === "http:"))) {
    throw new Error("MCP endpoint must use an approved HTTPS URL");
  }
  const headers = new Headers();
  if (entry.token_env) {
    const value = process.env[entry.token_env];
    if (!value) throw new Error("Registered MCP token is missing");
    headers.set("Authorization", `Bearer ${value}`);
  }
  return { url, headers };
}

async function withClient<T>(entry: Registration, operation: (client: Client) => Promise<T>): Promise<T> {
  const { url, headers } = connectionOptions(entry);
  const transport = new StreamableHTTPClientTransport(url, {
    requestInit: { headers, redirect: "error" },
    fetch: (input, init) => {
      const signal = AbortSignal.timeout(requestTimeoutMs);
      return fetch(input, { ...init, redirect: "error", signal: init?.signal ? AbortSignal.any([signal, init.signal]) : signal });
    },
  });
  const client = new Client({ name: "stride-coach", version: "1" });
  try {
    await client.connect(transport, { timeout: requestTimeoutMs });
    return await operation(client);
  } finally {
    try {
      if (transport.sessionId) await transport.terminateSession();
    } finally {
      await client.close();
    }
  }
}

const publicInputTypes = new Set(["null", "boolean", "string", "integer", "number", "object", "array"]);
const athleteIdentity = /^(?:(?:stride|target)?(?:athlete|runner|user|account)(?:id|uuid|openid|token)?|openid|unionid|sessionid)$/i;

function isSchemaObject(value: unknown): value is Record<string, unknown> {
  return value !== null && typeof value === "object" && !Array.isArray(value);
}

function isClosedPublicInput(schema: unknown): boolean {
  if (!isSchemaObject(schema)) return false;
  const types = Array.isArray(schema.type) ? schema.type : [schema.type];
  if (!types.length || types.some((type) => typeof type !== "string" || !publicInputTypes.has(type))) return false;
  if (types.includes("object")) {
    const properties = schema.properties ?? {};
    if (schema.additionalProperties !== false || !isSchemaObject(properties) || "patternProperties" in schema) return false;
    for (const [property, child] of Object.entries(properties)) {
      if (athleteIdentity.test(property.replace(/[^a-z0-9]/gi, "")) || !isClosedPublicInput(child)) return false;
    }
  }
  return !types.includes("array") || (!("prefixItems" in schema) && isClosedPublicInput(schema.items));
}

async function findTool(client: Client, entry: Registration): Promise<RemoteTool> {
  let cursor: string | undefined;
  for (let page = 0; page < 6; page++) {
    const result = await client.listTools(cursor ? { cursor } : {}, { timeout: requestTimeoutMs });
    const target = result.tools.find((tool) => tool.name === entry.name);
    if (target) {
      if (!target.outputSchema || mcpSchemaDigest(target) !== entry.schema_sha256) throw new Error("Registered MCP tool schema does not match");
      if (target.annotations?.readOnlyHint !== true || target.annotations.destructiveHint === true) {
        throw new Error("Registered MCP tool must declare read-only behavior");
      }
      if (!isClosedPublicInput(target.inputSchema)) {
        throw new Error("Public MCP tools require closed inputs without athlete identity fields");
      }
      return target;
    }
    if (!result.nextCursor || result.nextCursor === cursor) break;
    cursor = result.nextCursor;
  }
  throw new Error("Registered MCP tool was not found");
}

function createTool(entry: Registration): RegisteredCoachTool {
  const { url } = connectionOptions(entry);
  if (mcpSchemaDigest({ inputSchema: entry.input_schema, outputSchema: entry.output_schema }) !== entry.schema_sha256) {
    throw new Error("Registered MCP configuration does not match the pinned schema");
  }
  if (!isClosedPublicInput(entry.input_schema)) {
    throw new Error("Public MCP tools require closed inputs without athlete identity fields");
  }
  const input = z.fromJSONSchema(entry.input_schema as Parameters<typeof z.fromJSONSchema>[0]);
  const outputSchema = z.fromJSONSchema(entry.output_schema as Parameters<typeof z.fromJSONSchema>[0]);
  if (!(input instanceof z.ZodObject) || !(outputSchema instanceof z.ZodObject)) {
    throw new Error("Registered MCP tools require object input and output schemas");
  }
  const tool = defineCoachTool({
    name: entry.id,
    description: typeof entry.input_schema.description === "string" ? entry.input_schema.description : entry.name,
    schema: input.strict(),
    handler: (args) =>
      withClient(entry, async (client) => {
        await findTool(client, entry);
        const reply = await client.callTool({ name: entry.name, arguments: args }, undefined, { timeout: requestTimeoutMs });
        if (reply.isError) throw new Error("MCP tool returned an error");
        return outputSchema.parse(reply.structuredContent);
      }),
  });
  const version = createHash("sha256")
    .update(stableJSON([url.href, entry.name, entry.schema_sha256]))
    .digest("hex");
  return { tool, outputSchema, source: "mcp", owner: entry.owner, version: `sha256-${version}` };
}

export function createRegisteredMcpTools(): RegisteredCoachTool[] {
  const value = process.env.COACH_MCP_TOOLS;
  if (!value) return [];
  const registered = z.array(registration).max(12).parse(JSON.parse(value));
  if (new Set(registered.map((entry) => entry.id)).size !== registered.length) throw new Error("Registered MCP tool IDs must be unique");
  return registered.map(createTool);
}
