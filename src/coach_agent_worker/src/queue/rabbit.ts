import { getLogger } from "@stride/common";
import { type Channel, type ChannelModel, type ConfirmChannel, connect, type Message } from "amqplib";
import type { PlanJobMessage } from "../job/model.js";
import type { QueuePublisher } from "../job/ports.js";
import { PublishRejectedError } from "../job/ports.js";
import { decodeMessage, encodeMessage } from "./codec.js";

const logger = getLogger("plan-job/queue");

/** Startup-connect retry policy (see PlanJobQueue.connectWithRetry). */
const defaultConnectRetry = { attempts: 10, delayMs: 1_000, maxDelayMs: 30_000 } as const;

/**
 * Queue names — deliberately distinct from the Go worker's `stride.jobs`* so a
 * plan-job worker and a Go worker can share the broker without interference.
 * Defaults live in the worker/API configs; declared idempotently at startup
 * (ADR 0030).
 */
export interface QueueTopology {
  work: string;
  retry: string;
  poison: string;
}

/** Owns the lifecycle of one RabbitMQ connection (mirrors Go `mq.Conn`). */
export class PlanJobQueue {
  private readonly owners = new WeakMap<Channel, ChannelModel>();
  private conn: ChannelModel | null = null;
  private opening: Promise<ChannelModel> | undefined;
  private stopped = false;
  private topology?: QueueTopology;
  private constructor(
    conn: ChannelModel,
    private readonly dial: () => Promise<ChannelModel>,
  ) {
    this.attach(conn);
  }
  private attach(conn: ChannelModel) {
    const retire = () => {
      if (this.conn === conn) this.conn = null;
    };
    conn.once("close", retire);
    conn.on("error", () => {
      if (this.conn !== conn) return;
      retire();
      logger.warn("plan-job broker connection failed");
      void conn.close().catch(() => undefined);
    });
    this.conn = conn;
    return conn;
  }
  private async connection() {
    if (this.stopped) throw new Error("mq: connection stopped");
    if (this.opening) return this.opening;
    if (this.conn) return this.conn;
    this.opening = this.dial()
      .then(async (conn) => {
        if (this.stopped) {
          await conn.close();
          throw new Error("mq: connection stopped");
        }
        this.attach(conn);
        try {
          if (this.topology) await this.declare(conn, this.topology);
          return conn;
        } catch (error) {
          if (this.conn === conn) this.conn = null;
          await conn.close().catch(() => undefined);
          throw error;
        }
      })
      .finally(() => {
        this.opening = undefined;
      });
    return this.opening;
  }

  static async connect(url: string): Promise<PlanJobQueue> {
    return new PlanJobQueue(await connect(url), () => connect(url));
  }

  /**
   * Connect until the broker answers or the attempt budget runs out. The
   * worker's startup path must not exit on a broker blip: k8s crash-loop
   * backoff (10s..300s) would stretch a 15-30s broker restart into minutes
   * of downtime (#493). Policy: doubling from 1s to a 30s cap, 10 attempts
   * (~3min) — sized for a rabbitmq Recreate roll, matching the Go worker's
   * mq.DialWithRetry.
   */
  static async connectWithRetry(url: string, deps: { connect?: typeof connect; sleep?: (ms: number) => Promise<void> } = {}): Promise<PlanJobQueue> {
    const dial = deps.connect ?? connect;
    const sleep = deps.sleep ?? ((ms: number) => new Promise<void>((resolve) => setTimeout(resolve, ms)));
    let lastError: unknown;
    for (let attempt = 1; attempt <= defaultConnectRetry.attempts; attempt++) {
      try {
        return new PlanJobQueue(await dial(url), () => dial(url));
      } catch (error) {
        lastError = error;
        if (attempt === defaultConnectRetry.attempts) break;
        const waitMs = Math.min(defaultConnectRetry.delayMs * 2 ** (attempt - 1), defaultConnectRetry.maxDelayMs);
        logger.warn({ error: String(error), attempt, retryInMs: waitMs }, "mq: connect failed; retrying");
        await sleep(waitMs);
      }
    }
    throw new Error(`mq: connect failed after ${defaultConnectRetry.attempts} attempts, broker still unreachable`, {
      cause: lastError,
    });
  }

  isHealthy(): boolean {
    return !this.stopped && !this.opening && this.conn !== null;
  }
  owns(channel: Channel) {
    return this.isHealthy() && this.owners.get(channel) === this.conn;
  }
  async close() {
    this.stopped = true;
    const conn = this.conn;
    this.conn = null;
    await conn?.close();
    await this.opening?.catch(() => undefined);
  }

  /** Idempotently declare work/retry/poison; retry dead-letters expiry back to work. */
  async declareTopology(topology: QueueTopology): Promise<void> {
    await this.declare(await this.connection(), topology);
    this.topology = topology;
  }

  private async declare(conn: ChannelModel, topology: QueueTopology) {
    const ch = await conn.createChannel();
    ch.on("error", () => logger.warn("plan-job topology channel failed"));
    try {
      await ch.assertQueue(topology.work, { durable: true });
      await ch.assertQueue(topology.poison, { durable: true });
      await ch.assertQueue(topology.retry, {
        durable: true,
        arguments: { "x-dead-letter-exchange": "", "x-dead-letter-routing-key": topology.work },
      });
    } finally {
      await ch.close();
    }
  }

  /** Open a channel; `confirm = true` enables publisher confirms. */
  async openChannel(confirm: boolean): Promise<Channel> {
    const conn = await this.connection();
    const ch = await (confirm ? conn.createConfirmChannel() : conn.createChannel());
    ch.on("error", () => logger.warn("plan-job channel failed"));
    this.owners.set(ch, conn);
    if (!this.owns(ch)) {
      await ch.close().catch(() => undefined);
      throw new Error("mq: obsolete connection");
    }
    return ch;
  }
}

export class RabbitPublisher implements QueuePublisher {
  private ch: ConfirmChannel | null = null;
  private stopped = false;
  private opening: Promise<ConfirmChannel> | undefined;
  private constructor(
    private readonly queue: PlanJobQueue,
    private readonly topology: QueueTopology,
  ) {}

  static async create(queue: PlanJobQueue, topology: QueueTopology): Promise<RabbitPublisher> {
    const publisher = new RabbitPublisher(queue, topology);
    await publisher.channel();
    return publisher;
  }

  private async channel() {
    if (this.stopped) throw new PublishRejectedError("mq: publisher stopped");
    if (this.opening) return this.opening;
    if (this.ch && this.queue.owns(this.ch)) return this.ch;
    this.opening = this.queue
      .openChannel(true)
      .then(async (channel) => {
        const ch = channel as ConfirmChannel;
        if (this.stopped) {
          await ch.close();
          throw new Error("publisher stopped");
        }
        const retire = () => {
          if (this.ch === ch) this.ch = null;
        };
        ch.once("close", retire);
        ch.once("error", retire);
        this.ch = ch;
        return ch;
      })
      .catch(() => {
        throw new PublishRejectedError("mq: no publisher channel");
      })
      .finally(() => {
        this.opening = undefined;
      });
    return this.opening;
  }

  async close(): Promise<void> {
    this.stopped = true;
    const ch = this.ch;
    this.ch = null;
    await ch?.close();
    await this.opening?.catch(() => undefined);
  }

  isHealthy(): boolean {
    return !this.stopped && this.ch !== null && this.queue.owns(this.ch);
  }

  async publishWork(message: PlanJobMessage): Promise<void> {
    await this.publish(this.topology.work, message);
  }

  async publishRetry(message: PlanJobMessage, delayMs: number): Promise<void> {
    await this.publish(this.topology.retry, message, String(delayMs));
  }

  async publishPoison(message: PlanJobMessage): Promise<void> {
    await this.publish(this.topology.poison, message);
  }

  private async publish(routingKey: string, message: PlanJobMessage, expiration?: string): Promise<void> {
    const ch = await this.channel();
    if (this.stopped || this.ch !== ch || !this.queue.owns(ch)) throw new PublishRejectedError("mq: publisher channel retired");
    await new Promise<void>((resolve, reject) => {
      const timer = setTimeout(() => {
        if (this.ch === ch) this.ch = null;
        reject(new Error("mq: publish confirmation timed out"));
        void ch.close().catch(() => undefined);
      }, 30000);
      timer.unref();
      try {
        ch.publish(
          "",
          routingKey,
          encodeMessage(message),
          { contentType: "application/json", deliveryMode: 2, ...(expiration !== undefined ? { expiration } : {}) },
          (error: Error | null) => {
            clearTimeout(timer);
            if (!error) resolve();
            else reject(error.message === "message nacked" ? new PublishRejectedError(error.message) : error);
          },
        );
      } catch (error) {
        clearTimeout(timer);
        reject(error);
      }
    });
  }
}

export type DeliveryHandler = (message: PlanJobMessage, redelivered: boolean) => Promise<void>;

/** Consumes the work queue with manual acks (mirrors Go `mq.Consumer`). */
export class RabbitConsumer {
  private constructor(private readonly queue: PlanJobQueue) {}

  static create(queue: PlanJobQueue): RabbitConsumer {
    return new RabbitConsumer(queue);
  }

  /**
   * Consume until the connection closes. A rejected `handle` (infra fault) is
   * nacked with requeue so the broker redelivers when the fault clears; an
   * undecodable pointer is rejected without requeue (it can never be handled).
   */
  async run(topology: QueueTopology, prefetch: number, handle: DeliveryHandler): Promise<never> {
    const ch = await this.queue.openChannel(false);
    let cancel!: () => void;
    const ended = new Promise<never>((_, reject) => {
      cancel = () => reject(new Error("mq: consumer cancelled"));
      ch.once("close", () => reject(new Error("mq: consumer channel closed")));
      ch.once("error", (error) => reject(new Error("mq: consumer channel error", { cause: error })));
    });
    const start = async () => {
      await ch.prefetch(prefetch);
      await ch.assertQueue(topology.work, { durable: true });
      await ch.consume(
        topology.work,
        (message) => {
          if (message === null) return cancel();
          void this.handleDelivery(ch, message, handle).catch(() => logger.warn("plan-job delivery channel closed"));
        },
        { noAck: false },
      );
    };
    try {
      await Promise.race([ended, start()]);
      logger.info({ queue: topology.work, prefetch }, "plan-job consumer started");
      return await ended;
    } finally {
      await ch.close().catch(() => undefined);
    }
  }

  private async handleDelivery(ch: Channel, raw: Message, handle: DeliveryHandler): Promise<void> {
    let message: PlanJobMessage;
    try {
      message = decodeMessage(raw.content);
    } catch (error) {
      logger.warn({ bytes: raw.content.byteLength, error: String(error) }, "rejecting undecodable plan-job message");
      void ch.reject(raw, false);
      return;
    }
    logger.info({ jobId: message.jobId, userId: message.userId }, "plan-job message received");
    try {
      await handle(message, raw.fields.redelivered);
      void ch.ack(raw);
    } catch (error) {
      logger.warn({ jobId: message.jobId, error: String(error) }, "plan-job handler faulted, requeueing");
      void ch.nack(raw, false, true);
    }
  }
}
