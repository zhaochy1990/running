import assert from "node:assert/strict";
import test from "node:test";
import type { ChannelModel } from "amqplib";
import { PlanJobQueue } from "../../src/queue/rabbit.js";

const fakeModel = (): ChannelModel => ({ once: () => undefined, on: () => undefined }) as unknown as ChannelModel;

test("connectWithRetry retries with doubling delays until the broker answers", async () => {
  const failures = [new Error("refused"), new Error("refused")];
  let dialed = 0;
  const connect = async (): Promise<ChannelModel> => {
    dialed += 1;
    const failure = failures[dialed - 1];
    if (failure) throw failure;
    return fakeModel();
  };
  const waits: number[] = [];

  const queue = await PlanJobQueue.connectWithRetry("amqp://x", {
    connect,
    sleep: async (ms) => void waits.push(ms),
  });

  assert.ok(queue instanceof PlanJobQueue);
  assert.equal(dialed, 3);
  assert.deepEqual(waits, [1_000, 2_000]);
});

test("connectWithRetry caps the delay, keeps the cause, and gives up after the budget", async () => {
  const refusal = new Error("final refusal");
  const connect = async (): Promise<ChannelModel> => {
    throw refusal;
  };
  const waits: number[] = [];

  await assert.rejects(PlanJobQueue.connectWithRetry("amqp://x", { connect, sleep: async (ms) => void waits.push(ms) }), (error: unknown) => {
    assert.ok(error instanceof Error);
    assert.match(error.message, /after 10 attempts/);
    assert.equal(error.cause, refusal);
    return true;
  });
  // 10 attempts → 9 waits: 1s,2s,4s,8s,16s, then capped at 30s
  assert.deepEqual(waits, [1_000, 2_000, 4_000, 8_000, 16_000, 30_000, 30_000, 30_000, 30_000]);
});

test("a socket error retires the channel, a later request reconnects once, close stops redial", async () => {
  const { EventEmitter } = await import("node:events");
  const { RabbitPublisher } = await import("../../src/queue/rabbit.js");
  const calls: number[] = [];
  const models: InstanceType<typeof EventEmitter>[] = [];
  const dial = async () => {
    const id = models.length;
    const ch = Object.assign(new EventEmitter(), {
      assertQueue: async () => {},
      close: async () => {
        ch.emit("close");
      },
      publish: (...args: unknown[]) => {
        calls.push(id);
        (args.at(-1) as () => void)();
      },
    });
    const model = Object.assign(new EventEmitter(), {
      createChannel: async () => ch,
      createConfirmChannel: async () => ch,
      close: async () => {
        model.emit("close");
      },
    });
    models.push(model);
    return model as unknown as ChannelModel;
  };
  const queue = await PlanJobQueue.connectWithRetry("test", { connect: dial });
  const pub = await RabbitPublisher.create(queue, { work: "w", retry: "r", poison: "p" });
  const send = () => pub.publishWork({ jobId: "id", userId: "u" });
  await send();
  models[0]!.emit("error", new Error("socket"));
  assert.equal(queue.isHealthy(), false);
  await Promise.all([send(), send()]);
  assert.deepEqual(calls, [0, 1, 1]);
  await pub.close();
  await queue.close();
  await assert.rejects(send());
  assert.equal(models.length, 2);
});
