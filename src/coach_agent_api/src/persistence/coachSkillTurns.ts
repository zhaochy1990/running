import type { ManagedSkillSelection } from "@stride/coach-agent";
import type { Pool, RowDataPacket } from "mysql2/promise";
import { TurnConflictError } from "../turn/errors.js";

const insertPin = "INSERT INTO coach_skill_turns (thread_id, client_turn_id, fingerprint, release_id) VALUES (?, ?, ?, ?)";

export class MySqlCoachSkillTurns implements ManagedSkillSelection {
  constructor(private readonly pool: Pool) {}

  async setup(): Promise<void> {
    await this.pool.query(`
      CREATE TABLE IF NOT EXISTS coach_skill_turns (
        thread_id VARCHAR(255) CHARACTER SET ascii NOT NULL,
        client_turn_id VARCHAR(128) CHARACTER SET ascii NOT NULL,
        fingerprint CHAR(64) CHARACTER SET ascii NOT NULL,
        release_id VARCHAR(128) CHARACTER SET ascii NULL,
        PRIMARY KEY (thread_id, client_turn_id)
      ) ENGINE=InnoDB
    `);
    await this.pool.query(`
      CREATE TABLE IF NOT EXISTS coach_skill_selections (
        thread_id VARCHAR(255) CHARACTER SET ascii NOT NULL,
        client_turn_id VARCHAR(128) CHARACTER SET ascii NOT NULL,
        entry_name VARCHAR(32) CHARACTER SET ascii NOT NULL,
        skill_id VARCHAR(128) CHARACTER SET ascii NOT NULL,
        PRIMARY KEY (thread_id, client_turn_id, entry_name),
        CONSTRAINT coach_skill_selection_turn FOREIGN KEY (thread_id, client_turn_id)
          REFERENCES coach_skill_turns (thread_id, client_turn_id) ON DELETE CASCADE
      ) ENGINE=InnoDB
    `);
  }

  async find(threadId: string, clientTurnId: string, entry: string): Promise<string | undefined> {
    const [rows] = await this.pool.execute<RowDataPacket[]>(
      "SELECT skill_id FROM coach_skill_selections WHERE thread_id=? AND client_turn_id=? AND entry_name=?",
      [threadId, clientTurnId, entry],
    );
    return rows[0]?.skill_id as string | undefined;
  }

  async save(threadId: string, clientTurnId: string, entry: string, skillId: string): Promise<void> {
    await this.pool.execute("INSERT INTO coach_skill_selections (thread_id, client_turn_id, entry_name, skill_id) VALUES (?, ?, ?, ?)", [
      threadId,
      clientTurnId,
      entry,
      skillId,
    ]);
  }

  async get(threadId: string, clientTurnId: string, fingerprint: string): Promise<{ releaseId: string | null } | undefined> {
    const [rows] = await this.pool.execute<RowDataPacket[]>("SELECT fingerprint, release_id FROM coach_skill_turns WHERE thread_id=? AND client_turn_id=?", [
      threadId,
      clientTurnId,
    ]);
    const row = rows[0];
    if (!row) return undefined;
    if (row.fingerprint !== fingerprint) throw new TurnConflictError("client_turn_id was reused with a different request");
    return { releaseId: row.release_id as string | null };
  }

  async pin(threadId: string, clientTurnId: string, fingerprint: string, releaseId: string | null, continuedFrom?: string): Promise<void> {
    const values = [threadId, clientTurnId, fingerprint, releaseId];
    if (!continuedFrom) {
      await this.pool.execute(insertPin, values);
      return;
    }
    const connection = await this.pool.getConnection();
    try {
      await connection.beginTransaction();
      await connection.execute(insertPin, values);
      await connection.execute(
        `INSERT INTO coach_skill_selections (thread_id, client_turn_id, entry_name, skill_id)
         SELECT thread_id, ?, entry_name, skill_id FROM coach_skill_selections WHERE thread_id=? AND client_turn_id=?`,
        [clientTurnId, threadId, continuedFrom],
      );
      await connection.commit();
    } catch (error) {
      await connection.rollback();
      throw error;
    } finally {
      connection.release();
    }
  }
}
