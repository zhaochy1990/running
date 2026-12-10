import type { Pool } from "mysql2/promise";
import type { MySqlConfig } from "../dto/config.js";
import { CoordinatedTurnRunner } from "../turn/coordinator.js";
import { MySqlSaver } from "./checkpointer.js";
import { MySqlCoachSkillTurns } from "./coachSkillTurns.js";
import { MySqlLotteryStore } from "./lottery.js";
import { MySqlLotteryFunnelStore } from "./lotteryFunnel.js";
import { MySqlLotteryStaffStore } from "./lotteryStaff.js";
import { createPool, ensureDatabase } from "./mysql.js";
import { MySqlCoachShareStore } from "./shares.js";
import { MySqlStore } from "./store.js";
import { MySqlThreadRaceTargetStore } from "./threadRaceTargets.js";
import { MySqlThreadLock, MySqlTurnReceiptStore } from "./turns.js";

export interface Persistence {
  checkpointer: MySqlSaver;
  store: MySqlStore;
  /** Coach chat share snapshots (#715). */
  shares: MySqlCoachShareStore;
  /** Lottery activity configuration domain (#863). */
  lottery: MySqlLotteryStore;
  /** Lottery staff whitelist admin CRUD (#867). */
  lotteryStaff: MySqlLotteryStaffStore;
  /** Lottery funnel event log + aggregation (#867). */
  lotteryFunnel: MySqlLotteryFunnelStore;
  /** Per-thread race target binding (#891 chat-native race strategy). */
  threadRaceTargets: MySqlThreadRaceTargetStore;
  turnCoordinator: CoordinatedTurnRunner;
  coachSkillTurns: MySqlCoachSkillTurns;
  pool: Pool;
  close(): Promise<void>;
}

export async function createPersistence(config: MySqlConfig, options: { turnLockWaitSeconds: number }): Promise<Persistence> {
  await ensureDatabase(config);
  const pool = createPool(config);
  try {
    const checkpointer = new MySqlSaver(pool);
    const store = new MySqlStore(pool);
    const shares = new MySqlCoachShareStore(pool);
    const lottery = new MySqlLotteryStore(pool);
    const lotteryStaff = new MySqlLotteryStaffStore(pool);
    const lotteryFunnel = new MySqlLotteryFunnelStore(pool);
    const threadRaceTargets = new MySqlThreadRaceTargetStore(pool);
    const coachSkillTurns = new MySqlCoachSkillTurns(pool);
    const turnReceipts = new MySqlTurnReceiptStore(pool, checkpointer);
    await checkpointer.setup();
    await store.setup();
    await shares.setup();
    await lottery.setup();
    await lotteryStaff.setup();
    await lotteryFunnel.setup();
    await threadRaceTargets.setup();
    await turnReceipts.setup();
    await coachSkillTurns.setup();
    return {
      checkpointer,
      store,
      shares,
      lottery,
      lotteryStaff,
      lotteryFunnel,
      threadRaceTargets,
      coachSkillTurns,
      turnCoordinator: new CoordinatedTurnRunner(turnReceipts, new MySqlThreadLock(config, options.turnLockWaitSeconds)),
      pool,
      close: () => pool.end(),
    };
  } catch (error) {
    await pool.end();
    throw error;
  }
}

export { MySqlSaver } from "./checkpointer.js";
export { MySqlLotteryStore } from "./lottery.js";
export { MySqlLotteryFunnelStore } from "./lotteryFunnel.js";
export { MySqlLotteryStaffStore } from "./lotteryStaff.js";
export { MySqlCoachShareStore } from "./shares.js";
export { MySqlStore } from "./store.js";
