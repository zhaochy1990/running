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
    token_env: z
      .string()
      .regex(/^[A-Z][A-Z0-9_]*$/)
      .optional(),
    schema_sha256: z.string().regex(/^[0-9a-f]{64}$/),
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

async function findTool(client: Client, entry: Registration): Promise<RemoteTool> {
  let cursor: string | undefined;
  for (let page = 0; page < 6; page++) {
    const result = await client.listTools(cursor ? { cursor } : {}, { timeout: requestTimeoutMs });
    const target = result.tools.find((tool) => tool.name === entry.name);
    if (target) {
      if (!target.outputSchema || mcpSchemaDigest(target) !== entry.schema_sha256) throw new Error("Registered MCP tool schema does not match");
      return target;
    }
    if (!result.nextCursor || result.nextCursor === cursor) break;
    cursor = result.nextCursor;
  }
  throw new Error("Registered MCP tool was not found");
}

async function createTool(entry: Registration): Promise<RegisteredCoachTool> {
  const descriptor = await withClient(entry, (client) => findTool(client, entry));
  const input = z.fromJSONSchema(descriptor.inputSchema as Parameters<typeof z.fromJSONSchema>[0]);
  const outputSchema = z.fromJSONSchema((descriptor.outputSchema ?? {}) as Parameters<typeof z.fromJSONSchema>[0]);
  if (!(input instanceof z.ZodObject) || !(outputSchema instanceof z.ZodObject)) {
    throw new Error("Registered MCP tools require object input and output schemas");
  }
  const tool = defineCoachTool({
    name: entry.id,
    description: descriptor.description || descriptor.title || entry.name,
    schema: input,
    handler: (args) =>
      withClient(entry, async (client) => {
        await findTool(client, entry);
        const reply = await client.callTool({ name: entry.name, arguments: args }, undefined, { timeout: requestTimeoutMs });
        if (reply.isError) throw new Error("MCP tool returned an error");
        return outputSchema.parse(reply.structuredContent);
      }),
  });
  return { tool, outputSchema, source: "mcp", version: "sha256-" + entry.schema_sha256 };
}

export async function createRegisteredMcpTools(): Promise<RegisteredCoachTool[]> {
  const value = process.env.COACH_MCP_TOOLS;
  if (!value) return [];
  const registered = z.array(registration).max(12).parse(JSON.parse(value));
  if (new Set(registered.map((entry) => entry.id)).size !== registered.length) throw new Error("Registered MCP tool IDs must be unique");
  return Promise.all(registered.map(createTool));
}
