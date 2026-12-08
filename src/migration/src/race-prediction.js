import { setTimeout as wait } from 'node:timers/promises';
import { pathToFileURL } from 'node:url';
import { parseArgs } from 'node:util';
import { users } from './users.js';

const productionJobsUrl = 'https://api.stride-running.cn/jobs';

async function requestJob(url, options) {
    const response = await fetch(url, { ...options, redirect: 'error' });
    if (!response.ok) throw new Error(`HTTP ${response.status}`);
    return response.json();
}

export async function backfillRaces({ userIds, token, runKey, jobsUrl = productionJobsUrl, timeoutMs = 60 * 60_000, pollMs = 10_000 }) {
    let failures = 0;
    const authorization = { 'X-Internal-Token': token };
    for (const userId of userIds) {
        let jobId;
        try {
            const result = await requestJob(jobsUrl, {
                method: 'POST',
                headers: {
                    ...authorization,
                    'Content-Type': 'application/json',
                    'Idempotency-Key': `race-detection-backfill:${runKey}:${userId}`,
                },
                body: JSON.stringify({ type: 'race_detection_backfill', user_id: userId }),
                signal: AbortSignal.timeout(30_000),
            });
            if (typeof result.job_id !== 'string' || !result.job_id) throw new Error('Missing job_id');
            jobId = result.job_id;
            const deadline = Date.now() + timeoutMs;
            for (;;) {
                const remaining = deadline - Date.now();
                if (remaining <= 0) throw new Error('Timed out waiting for the job');
                const state = await requestJob(`${jobsUrl}/${encodeURIComponent(jobId)}`, {
                    headers: authorization,
                    signal: AbortSignal.timeout(Math.min(remaining, 30_000)),
                });
                if (state.status === 'done') {
                    console.log(`done user=${userId} job=${jobId}`, state.result_json);
                    break;
                }
                if (state.status === 'failed') throw new Error(state.error_code ? `Job failed (${state.error_code})` : 'Job failed');
                if (state.status !== 'queued' && state.status !== 'running') throw new Error(`Unexpected job status: ${state.status}`);
                await wait(Math.min(pollMs, Math.max(0, deadline - Date.now())));
            }
        } catch (error) {
            failures += 1;
            console.error(`failed user=${userId}${jobId ? ` job=${jobId}` : ''}: ${error.message}`);
        }
    }
    console.log(`completed=${userIds.length - failures} failed=${failures}`);
    return failures === 0 ? 0 : 1;
}

async function main(args = process.argv.slice(2), env = process.env) {
    const { values } = parseArgs({
        args,
        options: { commit: { type: 'boolean' }, 'run-key': { type: 'string' }, user: { type: 'string', multiple: true } },
        allowPositionals: false,
    });
    const userIds = [...new Set(values.user ?? users)];
    if (userIds.some((userId) => !users.includes(userId))) throw new Error('--user must be a real user from users.js');
    if (!values.commit) {
        console.log(`dry-run users=${userIds.length}. Pass --commit --run-key <key> to enqueue jobs.`);
        return 0;
    }
    const runKey = values['run-key'];
    if (!runKey || !/^[A-Za-z0-9._-]{1,64}$/.test(runKey)) throw new Error('--run-key requires 1–64 letters, digits, periods, underscores, or hyphens');
    if (!env.STRIDE_INTERNAL_TOKEN) throw new Error('STRIDE_INTERNAL_TOKEN is required');
    return backfillRaces({ userIds, token: env.STRIDE_INTERNAL_TOKEN, runKey });
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
    try {
        process.exitCode = await main();
    } catch (error) {
        console.error(error.message);
        process.exitCode = 1;
    }
}
