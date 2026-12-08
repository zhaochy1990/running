import assert from 'node:assert/strict';
import { once } from 'node:events';
import { createServer } from 'node:http';
import test from 'node:test';
import { backfillRaces } from '../src/race-prediction.js';

async function serveJobs(t, handler) {
    const server = createServer(async (request, response) => {
        const chunks = [];
        for await (const chunk of request) chunks.push(chunk);
        response.setHeader('Content-Type', 'application/json');
        response.end(JSON.stringify(handler(request, Buffer.concat(chunks).toString())));
    });
    server.listen(0, '127.0.0.1');
    await once(server, 'listening');
    t.after(() => new Promise((resolve) => server.close(resolve)));
    return `http://127.0.0.1:${server.address().port}/jobs`;
}

test('a failed job stops polling immediately and later users still complete', async (t) => {
    const requests = [];
    const jobsUrl = await serveJobs(t, (request, payload) => {
        requests.push(`${request.method} ${request.url}`);
        if (request.method === 'POST') {
            const job = JSON.parse(payload);
            assert.equal(job.type, 'race_detection_backfill');
            assert.equal(request.headers['idempotency-key'], `race-detection-backfill:batch:${job.user_id}`);
            return { job_id: job.user_id };
        }
        if (request.url === '/jobs/first') return { status: 'failed', error_code: 'model_error' };
        return requests.filter((item) => item === 'GET /jobs/second').length === 1 ? { status: 'running' } : { status: 'done' };
    });

    const exitCode = await backfillRaces({ userIds: ['first', 'second'], token: 'test', runKey: 'batch', jobsUrl, pollMs: 0 });
    assert.equal(exitCode, 1);
    assert.deepEqual(requests, ['POST /jobs', 'GET /jobs/first', 'POST /jobs', 'GET /jobs/second', 'GET /jobs/second']);
});

test('polling a job that stays queued has a deadline', async (t) => {
    const jobsUrl = await serveJobs(t, (request) => (request.method === 'POST' ? { job_id: 'queued-job' } : { status: 'queued' }));
    const exitCode = await backfillRaces({ userIds: ['first'], token: 'test', runKey: 'batch', jobsUrl, timeoutMs: 30, pollMs: 100 });
    assert.equal(exitCode, 1);
});
