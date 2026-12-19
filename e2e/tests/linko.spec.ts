import { test, expect } from '@playwright/test';
import { spawn, type ChildProcessWithoutNullStreams } from 'node:child_process';
import fs from 'node:fs/promises';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

interface HarnessEndpoints {
  adminUrl: string;
  controlUrl: string;
}

function startE2EServer(): Promise<{
  proc: ChildProcessWithoutNullStreams;
  endpoints: HarnessEndpoints;
}> {
  const testDir = path.dirname(fileURLToPath(import.meta.url));
  const repoRoot = path.resolve(testDir, '../..');

  return new Promise((resolve, reject) => {
    const proc = spawn('go', ['run', './e2e/server'], {
      cwd: repoRoot,
      stdio: ['ignore', 'pipe', 'pipe'],
    });

    let stdoutBuf = '';
    let stderrBuf = '';
    let settled = false;

    const timer = setTimeout(() => {
      if (!settled) {
        settled = true;
        proc.kill('SIGTERM');
        reject(new Error(`Timed out waiting for E2E server.\nstderr:\n${stderrBuf}`));
      }
    }, 20_000);

    proc.stdout.on('data', (chunk: Buffer) => {
      stdoutBuf += chunk.toString('utf8');
      const lines = stdoutBuf.split('\n');
      for (const line of lines) {
        if (line.startsWith('READY ')) {
          if (!settled) {
            settled = true;
            clearTimeout(timer);
            try {
              const endpoints = JSON.parse(line.slice('READY '.length)) as HarnessEndpoints;
              resolve({ proc, endpoints });
            } catch (err) {
              proc.kill('SIGTERM');
              reject(err);
            }
          }
        }
      }
    });

    proc.stderr.on('data', (chunk: Buffer) => {
      stderrBuf += chunk.toString('utf8');
    });

    proc.on('exit', (code) => {
      if (!settled) {
        settled = true;
        clearTimeout(timer);
        reject(new Error(`E2E server exited early (${code}).\nstderr:\n${stderrBuf}`));
      }
    });
  });
}

async function stopE2EServer(proc: ChildProcessWithoutNullStreams): Promise<void> {
  if (proc.killed || proc.exitCode !== null) return;
  await new Promise<void>((resolve) => {
    const timer = setTimeout(() => {
      proc.kill('SIGKILL');
      resolve();
    }, 5_000);
    proc.once('exit', () => {
      clearTimeout(timer);
      resolve();
    });
    proc.kill('SIGTERM');
  });
}

test.describe('Linko E2E', () => {
  let proc: ChildProcessWithoutNullStreams;
  let endpoints: HarnessEndpoints;

  test.beforeAll(async () => {
    const started = await startE2EServer();
    proc = started.proc;
    endpoints = started.endpoints;
  });

  test.afterAll(async () => {
    if (proc) {
      await stopE2EServer(proc);
    }
  });

  test('captures MITM traffic, parses streaming & non-streaming LLM traffic, and renders UI live', async ({ page }) => {
    const pageErrors: Error[] = [];
    page.on('pageerror', (err) => pageErrors.push(err));

    await page.goto(endpoints.adminUrl);

    // Header and MITM tab should connect cleanly
    await expect(page.getByText('Connected')).toBeVisible();
    await expect(page.getByText('Online')).toBeVisible();
    await expect(page.getByText('Captured: 0')).toBeVisible();

    // 1. Trigger a real TLS MITM Anthropic streaming request (brotli compressed SSE)
    const triggerAnthropic = page.request.post(`${endpoints.controlUrl}/trigger/anthropic-stream`);

    // Check MITM traffic updates live
    await expect(page.getByText('Captured: 1')).toBeVisible();
    await expect(page.getByTitle('api.anthropic.com')).toBeVisible();
    await expect(page.getByText('/v1/messages')).toBeVisible();

    const anthropicResp = await triggerAnthropic;
    expect(anthropicResp.ok()).toBe(true);

    // Expand traffic item and verify request/response details & cURL escaping
    await page.getByTitle('Expand details').first().click();
    await expect(page.getByText('Request Headers')).toBeVisible();
    await expect(page.getByText('Request Body')).toBeVisible();
    await expect(page.getByText('Response Headers')).toBeVisible();
    await expect(page.getByText('Response Body')).toBeVisible();

    // Toggle Collapse Bodies -> Expand Bodies without losing expanded row
    await page.getByRole('button', { name: 'Collapse Bodies' }).click();
    await expect(page.getByRole('button', { name: 'Expand Bodies' })).toBeVisible();
    await page.getByRole('button', { name: 'Expand Bodies' }).click();
    await expect(page.getByRole('button', { name: 'Collapse Bodies' })).toBeVisible();

    // Verify Copy as cURL escapes single quotes inside header values
    await page.getByRole('button', { name: 'Copy as cURL' }).click();
    const copiedCurl = await page.evaluate(() => navigator.clipboard.readText());
    expect(copiedCurl).toContain("https://api.anthropic.com/v1/messages");
    expect(copiedCurl).toContain("user'\\''s-check");

    // Verify search filter works on MITM tab
    const searchInput = page.getByPlaceholder('Search URLs, domains...');
    await searchInput.fill('openai');
    await expect(page.getByText('/v1/messages')).toBeHidden();
    await page.getByTitle('Clear search').click();
    await expect(page.getByText('/v1/messages')).toBeVisible();

    // Verify status class, method and domain filters
    await page.getByRole('button', { name: 'No response' }).click();
    await expect(page.getByText('/v1/messages')).toBeHidden();
    await expect(page.getByText('No traffic matches the current filters')).toBeVisible();
    await page.getByRole('button', { name: '2xx' }).click();
    await expect(page.getByText('/v1/messages')).toBeVisible();
    await page.getByRole('button', { name: 'Clear Filters' }).click();
    await expect(page.getByRole('button', { name: 'No response' })).toHaveAttribute('aria-pressed', 'false');

    await page.getByLabel('Filter by method').selectOption('POST');
    await expect(page.getByText('/v1/messages')).toBeVisible();
    await page.getByLabel('Filter by domain').selectOption('api.anthropic.com');
    await expect(page.getByText('/v1/messages')).toBeVisible();
    await page.getByRole('button', { name: 'Clear Filters' }).click();
    await expect(page.getByText('/v1/messages')).toBeVisible();

    // 2. Switch to LLM tab and inspect streamed Anthropic conversation
    await page.getByRole('button', { name: 'LLM' }).click();

    const convButton = page.locator('button', { hasText: 'tachi-e2e-conv-1' });
    await expect(convButton).toBeVisible();
    await expect(convButton).toContainText('claude-3-5-sonnet-20241022');
    await expect(convButton).toContainText('Done');
    await expect(convButton).toContainText('60 tokens');

    // Completed conversation duration should stay frozen across time
    const durationSpan = convButton.locator('span').last();
    const durationBefore = await durationSpan.textContent();
    await page.waitForTimeout(1200);
    const durationAfter = await durationSpan.textContent();
    expect(durationAfter).toBe(durationBefore);

    // Select conversation and verify user message, thinking, tool call, and text reply
    await convButton.click();
    await expect(page.getByText('帮我查下天气')).toBeVisible();
    await expect(page.getByText('先检查城市参数')).toBeVisible();
    await expect(page.getByText('get_weather')).toBeVisible();
    await page.getByRole('button', { name: /Show arguments/i }).click();
    await expect(page.getByText('{"city":"Beijing"}')).toBeVisible();
    await expect(page.getByText('北京今天晴。').last()).toBeVisible();

    // 3. Trigger OpenAI gzip non-streaming request and verify live update in both tabs
    const openaiResp = await page.request.post(`${endpoints.controlUrl}/trigger/openai-chat`);
    expect(openaiResp.ok()).toBe(true);

    const openaiConvButton = page.locator('button', { hasText: 'tachi-e2e-conv-2' });
    await expect(openaiConvButton).toBeVisible();
    await expect(openaiConvButton).toContainText('gpt-4o');
    await expect(openaiConvButton).toContainText('24 tokens');
    await openaiConvButton.click();
    await expect(page.getByText('ping openai')).toBeVisible();
    await expect(page.getByText('OpenAI mock reply').last()).toBeVisible();

    // 4. Trigger Gemini streaming request and verify thinking, tool call, text, tokens
    const geminiResp = await page.request.post(`${endpoints.controlUrl}/trigger/gemini-stream`);
    expect(geminiResp.ok()).toBe(true);

    const geminiConvButton = page.locator('button', { hasText: 'tachi-e2e-conv-3' });
    await expect(geminiConvButton).toBeVisible();
    await expect(geminiConvButton).toContainText('gemini-2.5-flash');
    await expect(geminiConvButton).toContainText('Done');
    await expect(geminiConvButton).toContainText('42 tokens');
    await geminiConvButton.click();
    await expect(page.getByText('用 Gemini 查一下日程')).toBeVisible();
    await expect(page.getByText('规划查询步骤')).toBeVisible();
    await expect(page.getByText('list_events')).toBeVisible();
    await page.getByRole('button', { name: /Show arguments/i }).click();
    await expect(page.getByText('{"date":"today"}')).toBeVisible();
    await expect(page.getByText('今天安排空闲。').last()).toBeVisible();

    // Check MITM tab now shows 3 captured events including Gemini
    await page.getByRole('button', { name: 'MITM' }).click();
    await expect(page.getByText('Captured: 3')).toBeVisible();
    await expect(page.getByTitle('api.openai.com')).toBeVisible();
    await expect(page.getByTitle('generativelanguage.googleapis.com')).toBeVisible();

    // 4b. Verify bidirectional jump between LLM conversations and raw MITM requests
    // Jump from non-streaming OpenAI traffic row -> LLM conversation
    const openaiTrafficCard = page.locator('[id^="traffic-"]').filter({ hasText: 'api.openai.com' });
    await openaiTrafficCard.getByRole('button', { name: 'Conversation' }).click();
    await expect(page.getByText('ping openai')).toBeVisible();
    await expect(page.getByText('OpenAI mock reply').last()).toBeVisible();

    // Filter out OpenAI on the MITM tab, then jump back from the OpenAI message
    await page.getByRole('button', { name: 'MITM' }).click();
    await page.getByLabel('Filter by domain').selectOption('api.anthropic.com');
    await expect(openaiTrafficCard).toBeHidden();

    await page.getByRole('button', { name: 'LLM' }).click();
    await page.getByRole('button', { name: 'Raw request' }).last().click();
    // Should switch to MITM tab, clear conflicting filter, and expand the OpenAI request
    await expect(openaiTrafficCard).toBeVisible();
    await expect(openaiTrafficCard.getByText('Request Headers')).toBeVisible();
    await expect(page.getByLabel('Filter by domain')).toHaveValue('');

    // 5. Verify Clear works on both MITM and LLM tabs
    await page.getByRole('button', { name: 'Clear Traffic' }).click();
    await expect(page.getByText('Captured: 0')).toBeVisible();
    await expect(page.getByText('No traffic data available')).toBeVisible();

    await page.getByRole('button', { name: 'LLM' }).click();
    await page.getByTitle('Clear conversations').click();
    await expect(page.getByText('No conversations yet')).toBeVisible();

    // 6. Record a live session in Web UI, download it, clear UI, and replay via timeline
    await page.getByRole('button', { name: 'Record', exact: true }).click();
    const stopBtn = page.getByRole('button', { name: /^Stop \(/ });
    await expect(stopBtn).toBeVisible();

    const recResp = await page.request.post(`${endpoints.controlUrl}/trigger/anthropic-stream`);
    expect(recResp.ok()).toBe(true);
    await expect(page.locator('button', { hasText: 'tachi-e2e-conv-1' })).toContainText('Done');

    const [download] = await Promise.all([
      page.waitForEvent('download'),
      stopBtn.click(),
    ]);
    const savedRecPath = path.join(os.tmpdir(), `linko-e2e-${Date.now()}.linko.jsonl`);
    await download.saveAs(savedRecPath);

    const recContent = await fs.readFile(savedRecPath, 'utf8');
    expect(recContent).toContain('"type":"meta"');
    expect(recContent).toContain('"masked":true');
    expect(recContent).toContain('api.anthropic.com');
    expect(recContent).not.toContain('e2e-secret-key');

    // Clear both views before loading the recording file
    await page.getByTitle('Clear conversations').click();
    await expect(page.getByText('No conversations yet')).toBeVisible();
    await page.getByRole('button', { name: 'MITM' }).click();
    await page.getByRole('button', { name: 'Clear Traffic' }).click();
    await expect(page.getByText('Captured: 0')).toBeVisible();

    // Load the downloaded .linko.jsonl file into timeline playback
    await page.locator('input[type="file"]').setInputFiles(savedRecPath);
    await fs.rm(savedRecPath, { force: true });

    await expect(page.getByText('Playback', { exact: true }).first()).toBeVisible();
    await expect(page.getByLabel('Playback timeline')).toBeVisible();

    // Wait for timed playback to complete (or fast-forward) and verify traffic + LLM views
    await expect(page.getByText('Captured: 1')).toBeVisible();
    await page.getByRole('button', { name: 'LLM' }).click();
    await expect(page.locator('button', { hasText: 'tachi-e2e-conv-1' })).toContainText('Done');

    // Scrub timeline back to 0ms, verify cleared/beginning, then Instant replay to end
    const slider = page.getByLabel('Playback timeline');
    await slider.fill('0');
    await slider.dispatchEvent('change');
    await page.getByRole('button', { name: 'Instant' }).click();
    const replayedConv = page.locator('button', { hasText: 'tachi-e2e-conv-1' });
    await expect(replayedConv).toContainText('60 tokens');
    await replayedConv.click();
    await expect(page.getByText('北京今天晴。').last()).toBeVisible();

    // Exit playback and return to live connected state
    await page.getByRole('button', { name: 'Exit Playback' }).click();
    await expect(page.getByText('Connected')).toBeVisible();
    await expect(page.getByLabel('Playback timeline')).toBeHidden();

    expect(pageErrors).toEqual([]);
  });
});
