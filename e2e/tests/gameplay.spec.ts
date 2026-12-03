import { expect, test, type APIRequestContext, type BrowserContext, type Locator, type Page } from '@playwright/test';
import fs from 'fs';
import zlib from 'zlib';
import { workerBaseURL } from '../fixtures/servers';

// Gameplay e2e (ticket #109): lobby + session start, first slice of the
// single-session suite. Unlike the editor suites, gameplay is anonymous and
// involves multiple actors, so each test drives a separate browser context per
// actor (mod + players) through the real invite-link/join flow, instead of the
// editorTest/editorPage fixtures.

// Each worker has its own SQLite file (fixtures/servers.ts), but tests within a
// worker still share one, so every test uses a unique prefix and cleans up what
// it created.
const unique = () => String(Date.now());

const BASE_URL = workerBaseURL();
const DEV_USER = 'alice';

// Build the same unsigned (alg "none") dev-mode mock JWT the client produces
// for ?mockUser login. Editor data is seeded via the API with this token; the
// gameplay endpoints themselves are anonymous.
function b64url(s: string): string {
  return Buffer.from(s, 'utf8')
    .toString('base64')
    .replace(/\+/g, '-')
    .replace(/\//g, '_')
    .replace(/=+$/, '');
}
function buildMockToken(name: string): string {
  const header = b64url(JSON.stringify({ alg: 'none', typ: 'JWT' }));
  const payload = b64url(
    JSON.stringify({ sub: `dev|${name}`, exp: Math.floor(Date.now() / 1000) + 60 * 60 }),
  );
  return `${header}.${payload}.`;
}
const token = buildMockToken(DEV_USER);

// --- Color distance (for the team-palette assertions) ---------------------

/** Parse `rgb(r, g, b)` / `rgba(r, g, b, a)` into 0-255 channels. */
function parseRgb(css: string): [number, number, number] {
  const m = /rgba?\(\s*(\d+)\s*,\s*(\d+)\s*,\s*(\d+)/.exec(css);
  if (!m) throw new Error(`not an rgb color: ${css}`);
  return [Number(m[1]), Number(m[2]), Number(m[3])];
}

/**
 * CIE76 color distance in Lab space: 0 is identical, ~2.3 is the
 * "just noticeable" threshold, and anything under ~25 reads as the same color
 * family in a different light. Cheap and good enough to catch the palette bug
 * this guards (the old leader/runner-up pair measured 8.8).
 */
function deltaE76(a: [number, number, number], b: [number, number, number]): number {
  const [l1, l2] = [lab(a), lab(b)];
  return Math.sqrt((l1[0] - l2[0]) ** 2 + (l1[1] - l2[1]) ** 2 + (l1[2] - l2[2]) ** 2);
}

function lab(rgbv: [number, number, number]): [number, number, number] {
  const lin = rgbv.map(c => {
    const s = c / 255;
    return s <= 0.04045 ? s / 12.92 : ((s + 0.055) / 1.055) ** 2.4;
  });
  const x = (lin[0] * 0.4124564 + lin[1] * 0.3575761 + lin[2] * 0.1804375) / 0.95047;
  const y = lin[0] * 0.2126729 + lin[1] * 0.7151522 + lin[2] * 0.0721750;
  const z = (lin[0] * 0.0193339 + lin[1] * 0.1191920 + lin[2] * 0.9503041) / 1.08883;
  const f = (t: number) => (t > 216 / 24389 ? Math.cbrt(t) : (841 / 108) * t + 4 / 29);
  return [116 * f(y) - 16, 500 * (f(x) - f(y)), 200 * (f(y) - f(z))];
}

// --- PNG assertions for the score-graph export (ticket #240) --------------

/**
 * Decode a PNG produced by canvas.toBlob into raw RGBA pixels.
 *
 * Deliberately minimal: it handles what a browser canvas actually emits (8-bit,
 * color type 2 or 6, interlace off) and throws on anything else rather than
 * silently returning wrong pixels. Written by hand so the e2e suite keeps zero
 * extra dependencies.
 */
function decodePng(buf: Buffer) {
  const PNG_SIG = Buffer.from([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a]);
  if (buf.length < 8 || !buf.subarray(0, 8).equals(PNG_SIG)) {
    throw new Error('not a PNG');
  }

  let offset = 8;
  let width = 0;
  let height = 0;
  let bitDepth = 0;
  let colorType = 0;
  let interlace = 0;
  const idat: Buffer[] = [];

  while (offset + 8 <= buf.length) {
    const length = buf.readUInt32BE(offset);
    const type = buf.subarray(offset + 4, offset + 8).toString('ascii');
    const data = buf.subarray(offset + 8, offset + 8 + length);
    if (type === 'IHDR') {
      width = data.readUInt32BE(0);
      height = data.readUInt32BE(4);
      bitDepth = data[8];
      colorType = data[9];
      interlace = data[12];
    } else if (type === 'IDAT') {
      idat.push(Buffer.from(data));
    } else if (type === 'IEND') {
      break;
    }
    offset += 12 + length; // length + type + data + CRC
  }

  if (bitDepth !== 8 || interlace !== 0 || (colorType !== 2 && colorType !== 6)) {
    throw new Error(`unsupported PNG: bitDepth=${bitDepth} colorType=${colorType} interlace=${interlace}`);
  }
  const channels = colorType === 6 ? 4 : 3;

  const raw = zlib.inflateSync(Buffer.concat(idat));
  const stride = width * channels;
  const px = Buffer.alloc(height * stride);

  // Un-filter each scanline against the one before it (PNG spec §9).
  let pos = 0;
  for (let y = 0; y < height; y++) {
    const filter = raw[pos++];
    const line = raw.subarray(pos, pos + stride);
    pos += stride;
    const out = px.subarray(y * stride, (y + 1) * stride);
    const prev = y > 0 ? px.subarray((y - 1) * stride, y * stride) : null;
    for (let x = 0; x < stride; x++) {
      const a = x >= channels ? out[x - channels] : 0;
      const b = prev ? prev[x] : 0;
      const c = prev && x >= channels ? prev[x - channels] : 0;
      let value: number;
      switch (filter) {
        case 0: value = line[x]; break;
        case 1: value = line[x] + a; break;
        case 2: value = line[x] + b; break;
        case 3: value = line[x] + ((a + b) >> 1); break;
        case 4: {
          const p = a + b - c;
          const pa = Math.abs(p - a), pb = Math.abs(p - b), pc = Math.abs(p - c);
          value = line[x] + (pa <= pb && pa <= pc ? a : pb <= pc ? b : c);
          break;
        }
        default: throw new Error(`bad PNG filter type ${filter} on row ${y}`);
      }
      out[x] = value & 0xff;
    }
  }

  return {
    width,
    height,
    /** [r, g, b] at (x, y); alpha is ignored (the export is opaque by design). */
    pixel(x: number, y: number): [number, number, number] {
      const i = y * stride + x * channels;
      return [px[i], px[i + 1], px[i + 2]];
    },
    /** Pixels in the rect that differ from white by more than a hair. */
    countInk(x0: number, y0: number, x1: number, y1: number): number {
      let n = 0;
      const left = Math.max(0, Math.floor(x0));
      const top = Math.max(0, Math.floor(y0));
      const right = Math.min(width, Math.ceil(x1));
      const bottom = Math.min(height, Math.ceil(y1));
      for (let y = top; y < bottom; y++) {
        for (let x = left; x < right; x++) {
          const [r, g, b] = this.pixel(x, y);
          if (r < 245 || g < 245 || b < 245) n++;
        }
      }
      return n;
    },
  };
}

// --- Editor seeding (via API, dev JWT) ------------------------------------

// Categories are a root model (ticket #179): the editor question API takes a
// category ID, so seed a category first.
async function createCategory(request: APIRequestContext, name: string): Promise<string> {
  const res = await request.post('/editor/category', {
    headers: { 'borttrivia-token': token },
    data: { name },
  });
  expect(res.ok()).toBeTruthy();
  return (await res.json()).id;
}

async function createQuestion(
  request: APIRequestContext,
  category: string,
  question: string,
  answer: string,
): Promise<string> {
  const categoryId = await createCategory(request, category);
  const res = await request.post('/editor/question', {
    headers: { 'borttrivia-token': token },
    data: { category: categoryId, question, answer },
  });
  expect(res.ok()).toBeTruthy();
  return (await res.json()).id;
}

// A question with NO category (ticket #184: hot-edit must not be blocked for
// these — the old free-text category was optional).
async function createNoCategoryQuestion(request: APIRequestContext, question: string, answer: string): Promise<string> {
  const res = await request.post('/editor/question', {
    headers: { 'borttrivia-token': token },
    data: { question, answer },
  });
  expect(res.ok()).toBeTruthy();
  return (await res.json()).id;
}

async function createRound(
  request: APIRequestContext,
  name: string,
  questionIds: string[],
  wagers: number[],
): Promise<string> {
  const res = await request.post('/editor/round', {
    headers: { 'borttrivia-token': token },
    data: { name, questions: questionIds, wagers },
  });
  expect(res.ok()).toBeTruthy();
  return (await res.json()).id;
}

async function createGame(request: APIRequestContext, name: string, roundId: string): Promise<string> {
  const res = await request.post('/editor/game', {
    headers: { 'borttrivia-token': token },
    data: { name, rounds: [roundId], round_names: { [roundId]: name } },
  });
  expect(res.ok()).toBeTruthy();
  return (await res.json()).id;
}

// Seed a startable game (one round with two questions) and return its ids.
async function seedStartableGame(request: APIRequestContext, prefix: string) {
  const q1 = await createQuestion(request, `e2e-cat-${prefix}`, `First question ${prefix}`, 'Answer one');
  const q2 = await createQuestion(request, `e2e-cat-${prefix}`, `Second question ${prefix}`, 'Answer two');
  const roundId = await createRound(request, `e2e-round-${prefix}`, [q1, q2], [100, 200]);
  const gameId = await createGame(request, `e2e-game-${prefix}`, roundId);
  return { gameId, roundId, qids: [q1, q2] };
}

// Create a multiple-choice question whose options are Answer A / B / C with C
// correct (the stored answer is derived from the correct option, ticket #160).
async function createMCQuestion(request: APIRequestContext, category: string, question: string): Promise<string> {
  const categoryId = await createCategory(request, category);
  const res = await request.post('/editor/question', {
    headers: { 'borttrivia-token': token },
    data: {
      category: categoryId,
      question,
      answer: '',
      question_type: 'multiple_choice',
      choices: [
        { text: 'Answer A', is_correct: false },
        { text: 'Answer B', is_correct: false },
        { text: 'Answer C', is_correct: true },
      ],
    },
  });
  expect(res.ok()).toBeTruthy();
  return (await res.json()).id;
}

// Seed a startable game whose first question is multiple choice (ticket #160).
async function seedStartableMCGame(request: APIRequestContext, prefix: string) {
  const q1 = await createMCQuestion(request, `e2e-cat-${prefix}`, `MC question ${prefix}`);
  const q2 = await createQuestion(request, `e2e-cat-${prefix}`, `Second question ${prefix}`, 'Answer two');
  const roundId = await createRound(request, `e2e-round-${prefix}`, [q1, q2], [100, 200]);
  const gameId = await createGame(request, `e2e-game-${prefix}`, roundId);
  return { gameId, roundId, qids: [q1, q2] };
}

// Create a risky-wager question (ticket #295): players bet any amount from 0
// up to maxWager (0.5 steps) at answer time, scoring +wager / -wager.
async function createRiskyQuestion(
  request: APIRequestContext,
  category: string,
  question: string,
  maxWager: number,
): Promise<string> {
  const categoryId = await createCategory(request, category);
  const res = await request.post('/editor/question', {
    headers: { 'borttrivia-token': token },
    data: { category: categoryId, question, answer: 'Risky answer', risky_wager: true, max_wager: maxWager },
  });
  expect(res.ok()).toBeTruthy();
  return (await res.json()).id;
}

// Seed a startable game whose first question is a risky-wager question (max
// wager 10).
async function seedStartableRiskyGame(request: APIRequestContext, prefix: string) {
  const q1 = await createRiskyQuestion(request, `e2e-cat-${prefix}`, `Risky question ${prefix}`, 10);
  const q2 = await createQuestion(request, `e2e-cat-${prefix}`, `Second question ${prefix}`, 'Answer two');
  const roundId = await createRound(request, `e2e-round-${prefix}`, [q1, q2], [100, 200]);
  const gameId = await createGame(request, `e2e-game-${prefix}`, roundId);
  return { gameId, roundId, qids: [q1, q2] };
}

// Create a bucketing question (ticket #164): items sorted into buckets, e.g.
// frog/lion/human into Amphibian/Mammal.
async function createBucketingQuestion(request: APIRequestContext, category: string, question: string): Promise<string> {
  const categoryId = await createCategory(request, category);
  const res = await request.post('/editor/question', {
    headers: { 'borttrivia-token': token },
    data: {
      category: categoryId,
      question,
      answer: '',
      question_type: 'bucketing',
      buckets: [{ text: 'Amphibian' }, { text: 'Mammal' }],
      items: [
        { text: 'frog', bucket: 'Amphibian' },
        { text: 'lion', bucket: 'Mammal' },
        { text: 'human', bucket: 'Mammal' },
      ],
    },
  });
  expect(res.ok()).toBeTruthy();
  return (await res.json()).id;
}

// Seed a startable game whose first question is bucketing (ticket #164).
async function seedStartableBucketingGame(request: APIRequestContext, prefix: string) {
  const q1 = await createBucketingQuestion(request, `e2e-cat-${prefix}`, `Bucketing question ${prefix}`);
  const q2 = await createQuestion(request, `e2e-cat-${prefix}`, `Second question ${prefix}`, 'Answer two');
  const roundId = await createRound(request, `e2e-round-${prefix}`, [q1, q2], [100, 200]);
  const gameId = await createGame(request, `e2e-game-${prefix}`, roundId);
  return { gameId, roundId, qids: [q1, q2] };
}

// Create an ordering question (ticket #213): the author's entry order is the
// correct order; the player-facing `ordered` column is shuffled pre-score
// (ticket #211).
async function createOrderingQuestion(request: APIRequestContext, category: string, question: string, orderedTexts: string[]): Promise<string> {
  const categoryId = await createCategory(request, category);
  const res = await request.post('/editor/question', {
    headers: { 'borttrivia-token': token },
    data: {
      category: categoryId,
      question,
      answer: '',
      question_type: 'ordering',
      ordered: orderedTexts.map(text => ({ text })),
    },
  });
  expect(res.ok()).toBeTruthy();
  return (await res.json()).id;
}

// Seed a startable game whose first question is ordering (ticket #214).
async function seedStartableOrderingGame(request: APIRequestContext, prefix: string) {
  const q1 = await createOrderingQuestion(request, `e2e-cat-${prefix}`, `Ordering question ${prefix}`, ['First', 'Second', 'Third']);
  const q2 = await createQuestion(request, `e2e-cat-${prefix}`, `Second question ${prefix}`, 'Answer two');
  const roundId = await createRound(request, `e2e-round-${prefix}`, [q1, q2], [100, 200]);
  const gameId = await createGame(request, `e2e-game-${prefix}`, roundId);
  return { gameId, roundId, qids: [q1, q2] };
}

// Create a numeric question (ticket #285): the answer is a single correct
// number, and every player submits a number.
async function createNumericQuestion(request: APIRequestContext, category: string, question: string, answer: string): Promise<string> {
  const categoryId = await createCategory(request, category);
  const res = await request.post('/editor/question', {
    headers: { 'borttrivia-token': token },
    data: {
      category: categoryId,
      question,
      answer,
      question_type: 'numeric',
    },
  });
  expect(res.ok()).toBeTruthy();
  return (await res.json()).id;
}

// Seed a startable game whose first question is numeric (ticket #285).
async function seedStartableNumericGame(request: APIRequestContext, prefix: string) {
  const q1 = await createNumericQuestion(request, `e2e-cat-${prefix}`, `Numeric question ${prefix}`, '100');
  const q2 = await createQuestion(request, `e2e-cat-${prefix}`, `Second question ${prefix}`, 'Answer two');
  const roundId = await createRound(request, `e2e-round-${prefix}`, [q1, q2], [100, 200]);
  const gameId = await createGame(request, `e2e-game-${prefix}`, roundId);
  return { gameId, roundId, qids: [q1, q2] };
}

// Create a session for the game; the response carries the mod's player id and
// one-time bearer credential (ticket #256).
async function createSession(request: APIRequestContext, name: string, gameId: string) {
  const res = await request.post('/gameplay/session', { data: { name, game_id: gameId } });
  expect(res.ok()).toBeTruthy();
  const json = await res.json();
  return { sessionId: json.id, modId: json.mod, modToken: json.player_token };
}

// Remove everything a test created so it doesn't leak into the shared dev DB.
async function cleanup(
  request: APIRequestContext,
  seeded: { gameId: string; roundId: string; qids: string[] },
  opts: { sessionId?: string; modId?: string; modToken?: string; playerIds?: string[] },
) {
  const { sessionId, modId, modToken, playerIds = [] } = opts;
  if (sessionId && modToken) {
    // Session deletion is moderator-gated by the bearer token header now.
    await request.delete(`/gameplay/session/${sessionId}`, { headers: { 'borttrivia-player-token': modToken } });
  }
  for (const pid of [modId, ...playerIds]) {
    if (pid) await request.delete(`/gameplay/player/${pid}`);
  }
  await request.delete(`/editor/game/${seeded.gameId}`);
  const roundIds = seeded.roundIds ?? [seeded.roundId];
  for (const rid of roundIds) await request.delete(`/editor/round/${rid}`);
  for (const qid of seeded.qids) await request.delete(`/editor/question/${qid}`);
}

// --- Actor helpers ---------------------------------------------------------

// Open the mod's lobby from the invite URL (session_id only — player_id is no
// longer a URL credential, ticket #256). The mod's player_id + bearer token are
// seeded into sessionStorage before the page loads, since the app no longer
// reads them from the URL. Pass mockUser to also log the mod page into the
// editor (dev-mode mock token), which the hot-edit modal needs to load the
// user's categories (ticket #180).
async function openModLobby(browser: { newContext: (o?: object) => Promise<BrowserContext> }, sessionId: string, modId: string, modToken: string, mockUser?: string) {
  const context = await browser.newContext({ baseURL: BASE_URL });
  const page = await context.newPage();
  await page.addInitScript(([id, token]) => {
    sessionStorage.setItem('player_id', id);
    sessionStorage.setItem('player_token', token);
  }, [modId, modToken]);
  const params = `session_id=${sessionId}${mockUser ? `&mockUser=${mockUser}` : ''}`;
  await page.goto(`/?${params}`);
  await expect(page.locator('.invite-link')).toBeVisible();
  return { context, page };
}

// Drive a player through the real join flow from the invite link: fill team
// name + real name, pick an icon, click "Join game", and wait for the reload
// that adds `player_id` to the URL. Returns the player page and its player id.
async function joinPlayer(
  browser: { newContext: (o?: object) => Promise<BrowserContext> },
  sessionId: string,
  teamName: string,
  realName: string,
) {
  const context = await browser.newContext({ baseURL: BASE_URL });
  const page = await context.newPage();
  await page.goto(`/?session_id=${sessionId}`);

  const teamInput = page.locator('input[placeholder="e.g. TriviaLover69"]');
  const realInput = page.locator('input[placeholder="e.g. Jim Bibby"]');
  await expect(teamInput).toBeVisible();
  await teamInput.fill(teamName);
  await realInput.fill(realName);

  // Pick an icon via the SelectIcon dropdown.
  await page.locator('.ant-select').click();
  await page.locator('.ant-select-dropdown:visible .ant-select-item-option').first().click();

  const joinButton = page.getByRole('button', { name: 'Join game', exact: true });
  await expect(joinButton).toBeEnabled();
  await joinButton.click();

  // Join reloads the page with the player credential in sessionStorage (no
  // player_id in the URL, ticket #256), and the card flips to "Update".
  await expect(page.getByRole('button', { name: 'Update', exact: true })).toBeVisible({ timeout: 30000 });
  const playerId = await page.evaluate(() => sessionStorage.getItem('player_id'));
  expect(playerId).toBeTruthy();

  return { context, page, playerId };
}

test.describe('gameplay lobby & session start', () => {
  test('mod lobby shows invite link, start button and roster title', async ({ browser, request }) => {
    test.setTimeout(60000);
    const prefix = unique();
    const seeded = await seedStartableGame(request, prefix);
    const { sessionId, modId, modToken } = await createSession(request, `e2e-session-${prefix}`, seeded.gameId);

    const { context, page } = await openModLobby(browser, sessionId, modId, modToken);

    await expect(page.locator('.invite-link')).toHaveValue(`${BASE_URL}?session_id=${sessionId}`);
    await expect(page.locator('.start-button')).toBeVisible();
    await expect(page.getByText('Players:', { exact: true })).toBeVisible();

    await context.close();
    await cleanup(request, seeded, { sessionId, modId, modToken });
  });

  test('player joins via invite link, edits team/icon and appears in mod roster', async ({ browser, request }) => {
    test.setTimeout(60000);
    const prefix = unique();
    const seeded = await seedStartableGame(request, prefix);
    const { sessionId, modId, modToken } = await createSession(request, `e2e-session-${prefix}`, seeded.gameId);

    const { context: modContext, page: modPage } = await openModLobby(browser, sessionId, modId, modToken);

    const teamName = `Team ${prefix}`;
    const renamed = `Renamed ${prefix}`;
    const { context: playerContext, page: playerPage, playerId } = await joinPlayer(
      browser,
      sessionId,
      teamName,
      `Player ${prefix}`,
    );

    // The mod roster picks up the joined player (state bump -> refetch).
    await expect(modPage.locator('.ant-card').filter({ hasText: teamName })).toBeVisible({ timeout: 30000 });

    // A non-mod player sees the "Other Players:" roster title.
    await expect(playerPage.getByText('Other Players:', { exact: true })).toBeVisible();

    // Editing the team name and clicking Update is reflected in the mod roster.
    await playerPage.locator('input[placeholder="e.g. TriviaLover69"]').fill(renamed);
    await expect(playerPage.getByRole('button', { name: 'Update', exact: true })).toBeEnabled();
    await playerPage.getByRole('button', { name: 'Update', exact: true }).click();
    await expect(modPage.locator('.ant-card').filter({ hasText: renamed })).toBeVisible({ timeout: 30000 });

    await playerContext.close();
    await modContext.close();
    await cleanup(request, seeded, { sessionId, modId, modToken, playerIds: [playerId] });
  });

  test('session start flips both contexts to the active game and the mod can advance', async ({ browser, request }) => {
    test.setTimeout(90000);
    const prefix = unique();
    const seeded = await seedStartableGame(request, prefix);
    const { sessionId, modId, modToken } = await createSession(request, `e2e-session-${prefix}`, seeded.gameId);

    const { context: modContext, page: modPage } = await openModLobby(browser, sessionId, modId, modToken);
    await expect(modPage.locator('.start-button')).toBeVisible();

    const { context: playerContext, page: playerPage, playerId } = await joinPlayer(
      browser,
      sessionId,
      `Team ${prefix}`,
      `Player ${prefix}`,
    );

    // Start the game.
    await modPage.locator('.start-button').click();

    // Both the mod and the player transition lobby -> active game.
    await expect(modPage.locator('.active-game')).toBeVisible({ timeout: 30000 });
    await expect(playerPage.locator('.active-game')).toBeVisible({ timeout: 30000 });

    // The active question starts at the first question.
    await expect(modPage.locator('.active-question-box')).toContainText(`First question ${prefix}`, {
      timeout: 30000,
    });

    // The mod advances to the next question and the active question changes.
    await modPage.getByRole('button', { name: 'Next Question', exact: true }).click();
    await expect(modPage.locator('.active-question-box')).toContainText(`Second question ${prefix}`, {
      timeout: 30000,
    });

    await playerContext.close();
    await modContext.close();
    await cleanup(request, seeded, { sessionId, modId, modToken, playerIds: [playerId] });
  });
});

// --- Ticket #110: question flow, answering & wagering ---------------------

// The player's answer card: the Card wrapping the "Your answer" textarea.
function playerAnswerCard(page: Page) {
  return page.locator('.ant-card').filter({ has: page.locator('textarea[placeholder="Your answer"]') });
}

// Drive the ordering reorder grid (ticket #214) to a target order: for each
// position, find the item that belongs there and keep clicking its row's up
// button until it lands at that position. The grid always holds a permutation
// of the items, so the target is always reachable. If the shuffle already
// matched the target (no moves needed), nudge the first item down and back so
// the answer counts as edited and the submit button enables.
async function reorderGridTo(card: Locator, target: string[]) {
  const rows = card.locator('.ordered-answer-row');
  let moved = false;
  for (let pos = 0; pos < target.length; pos++) {
    const wanted = target[pos];
    for (;;) {
      const texts = (await rows.locator('.ordered-answer-text').allTextContents()).map((t) => t.trim());
      const idx = texts.indexOf(wanted);
      if (idx === pos) break;
      expect(idx).toBeGreaterThan(pos);
      await rows.nth(idx).getByRole('button', { name: `Move ${wanted} up` }).click();
      moved = true;
    }
  }
  if (!moved) {
    const texts = (await rows.locator('.ordered-answer-text').allTextContents()).map((t) => t.trim());
    await rows.nth(0).getByRole('button', { name: `Move ${texts[0]} down` }).click();
    await rows.nth(1).getByRole('button', { name: `Move ${texts[0]} up` }).click();
  }
}

// Read the mod's view of answers for one question (round/question indices),
// authenticated as the mod via the bearer token header (ticket #256).
async function getAnswersAsMod(
  request: APIRequestContext,
  sessionId: string,
  modId: string,
  modToken: string,
  roundIndex: number,
  questionIndex: number,
): Promise<any> {
  const res = await request.get(
    `/gameplay/session/${sessionId}/answers?round_id=${roundIndex}&question_id=${questionIndex}`,
    { headers: { 'borttrivia-player-token': modToken } },
  );
  expect(res.ok()).toBeTruthy();
  return await res.json();
}

// Answers a player has submitted for one question, oldest first.
async function playerAnswers(
  request: APIRequestContext,
  sessionId: string,
  modId: string,
  modToken: string,
  playerId: string,
  roundIndex: number,
  questionIndex: number,
): Promise<any[]> {
  const data = await getAnswersAsMod(request, sessionId, modId, modToken, roundIndex, questionIndex);
  const team = data.answers.find((a: any) => a.player_id === playerId);
  return team?.answers ?? [];
}

test.describe('gameplay question flow, answering & wagering', () => {
  test('mod advances, player sees question/category, submits and edits/resends an answer', async ({
    browser,
    request,
  }) => {
    test.setTimeout(90000);
    const prefix = unique();
    const seeded = await seedStartableGame(request, prefix);
    const { sessionId, modId, modToken } = await createSession(request, `e2e-session-${prefix}`, seeded.gameId);

    const { context: modContext, page: modPage } = await openModLobby(browser, sessionId, modId, modToken);
    const { context: playerContext, page: playerPage, playerId } = await joinPlayer(
      browser,
      sessionId,
      `Team ${prefix}`,
      `Player ${prefix}`,
    );

    // Start the game; both contexts enter the active game.
    await modPage.locator('.start-button').click();
    await expect(modPage.locator('.active-game')).toBeVisible({ timeout: 30000 });
    await expect(playerPage.locator('.active-game')).toBeVisible({ timeout: 30000 });

    // Mod advances to the second question (GameControlCard -> SetQuestion).
    await modPage.getByRole('button', { name: 'Next Question', exact: true }).click();
    await expect(modPage.locator('.active-question-box')).toContainText(`Second question ${prefix}`, {
      timeout: 30000,
    });

    // The player sees the advanced question text and its category.
    await expect(playerPage.locator('.active-question-box')).toContainText(`Second question ${prefix}`, {
      timeout: 30000,
    });
    await expect(
      playerPage.locator('.ant-breadcrumb').getByText(`e2e-cat-${prefix}`, { exact: true }),
    ).toBeVisible({ timeout: 30000 });

    // Player submits an answer (wager 100 + text).
    const card = playerAnswerCard(playerPage);
    await card.locator('textarea[placeholder="Your answer"]').fill('First answer');
    await card.locator('.ant-radio-button-wrapper').filter({ hasText: '100' }).click();
    const answerButton = card.getByRole('button', { name: 'Answer', exact: true });
    await expect(answerButton).toBeEnabled();
    await answerButton.click();

    await expect
      .poll(async () => (await playerAnswers(request, sessionId, modId, modToken, playerId, 0, 1)).length)
      .toBe(1);
    expect((await playerAnswers(request, sessionId, modId, modToken, playerId, 0, 1))[0].answer).toBe('First answer');

    // Edit & resend: the submit button flips to "Update".
    await card.locator('textarea[placeholder="Your answer"]').fill('Edited answer');
    const updateButton = card.getByRole('button', { name: 'Update', exact: true });
    await expect(updateButton).toBeEnabled();
    await updateButton.click();

    await expect
      .poll(async () => (await playerAnswers(request, sessionId, modId, modToken, playerId, 0, 1)).length)
      .toBe(2);
    const resent = await playerAnswers(request, sessionId, modId, modToken, playerId, 0, 1);
    expect(resent[resent.length - 1].answer).toBe('Edited answer');

    await playerContext.close();
    await modContext.close();
    await cleanup(request, seeded, { sessionId, modId, modToken, playerIds: [playerId] });
  });

  test('wagering: a player picks a wager via WagerManager and it is recorded on the answer', async ({
    browser,
    request,
  }) => {
    test.setTimeout(90000);
    const prefix = unique();
    const seeded = await seedStartableGame(request, prefix);
    const { sessionId, modId, modToken } = await createSession(request, `e2e-session-${prefix}`, seeded.gameId);

    const { context: modContext, page: modPage } = await openModLobby(browser, sessionId, modId, modToken);
    const { context: playerContext, page: playerPage, playerId } = await joinPlayer(
      browser,
      sessionId,
      `Team ${prefix}`,
      `Player ${prefix}`,
    );

    await modPage.locator('.start-button').click();
    await expect(playerPage.locator('.active-game')).toBeVisible({ timeout: 30000 });

    const card = playerAnswerCard(playerPage);

    // WagerManager exposes the round's wager options as selectable radio buttons.
    await expect(card.locator('.ant-radio-button-wrapper').filter({ hasText: '100' })).toBeVisible({
      timeout: 30000,
    });
    await expect(card.locator('.ant-radio-button-wrapper').filter({ hasText: '200' })).toBeVisible();

    // A wager is required: with only an answer typed the submit button stays disabled.
    await card.locator('textarea[placeholder="Your answer"]').fill('Wagered answer');
    await expect(card.getByRole('button', { name: 'Answer', exact: true })).toBeDisabled();

    // Select wager 200 and submit.
    await card.locator('.ant-radio-button-wrapper').filter({ hasText: '200' }).click();
    const answerButton = card.getByRole('button', { name: 'Answer', exact: true });
    await expect(answerButton).toBeEnabled();
    await answerButton.click();

    await expect
      .poll(async () => (await playerAnswers(request, sessionId, modId, modToken, playerId, 0, 0)).length)
      .toBe(1);
    const recorded = await playerAnswers(request, sessionId, modId, modToken, playerId, 0, 0);
    expect(recorded[0].wager).toBe(200);

    await playerContext.close();
    await modContext.close();
    await cleanup(request, seeded, { sessionId, modId, modToken, playerIds: [playerId] });
  });
});

// --- Ticket #111: scoring, scoreboard & statuses --------------------------

// Drive the player's answer card to submit an answer with a wager.
async function answerQuestion(page: Page, wager: number, answer: string) {
  const card = playerAnswerCard(page);
  // Wait for the answer card to settle into a fresh state (empty textarea).
  // AnswerQuestion's componentDidUpdate resets answer/wager/dirty whenever the
  // question/round prop changes, so if we interact before the player's long-poll
  // has received the advanced question, the reset wipes our input and the Answer
  // button stays disabled. Waiting for the empty textarea closes that race.
  await expect(card.locator('textarea[placeholder="Your answer"]')).toHaveValue('');
  await card.locator('textarea[placeholder="Your answer"]').fill(answer);
  await card.locator('.ant-radio-button-wrapper').filter({ hasText: String(wager) }).click();
  const button = card.getByRole('button', { name: 'Answer', exact: true });
  await expect(button).toBeEnabled();
  await button.click();
}

// Judge the joined players in the mod's scorer and submit. The judgment lives
// in each player's scorer card; the Score button itself is the mod's control
// card (GameControlCard) under the question, and only enables once every active
// player has been judged.
//
// With teamNames given, each named team's card is judged in turn (a multi-team
// game). Without them there is one player and the scorer's single check/close
// button is the target.
async function scoreCurrentQuestion(modPage: Page, correct: boolean, teamNames?: string[]) {
  const scorer = modPage.locator('.player-scorer');
  const icon = `button:has(.anticon-${correct ? 'check' : 'close'})`;
  if (teamNames) {
    for (const team of teamNames) {
      const card = scorer.locator('.ant-card').filter({ hasText: team });
      await expect(card).toBeVisible({ timeout: 30000 });
      await card.locator(icon).click();
    }
  } else {
    await scorer.locator(icon).click();
  }
  const scoreButton = modPage.locator('.game-control-card').getByRole('button', { name: 'Score', exact: true });
  await expect(scoreButton).toBeEnabled();
  await scoreButton.click();
}

// Pick an emoji from the open reaction picker popover. The picker virtualizes
// its emoji grid (only the in-viewport emojis are in the DOM), so search first
// to narrow the results to the target, then click its button by unified code.
async function pickEmoji(page: Page, search: string, unified: string) {
  const popover = page.locator('.ant-popover:visible');
  // Regression guard (ticket #156): the picker's preview strip (a 70px-tall,
  // top-bordered bar rendered by emoji-picker-react) must be disabled via
  // previewConfig.showPreview=false — the top-level showPreview prop is
  // ignored in v4.19.1, so this catches that silently doing nothing.
  const previewCount = await popover.evaluate((el) =>
    Array.from(el.querySelectorAll('div')).filter((d) => {
      const cs = getComputedStyle(d);
      return parseFloat(cs.borderTopWidth) > 0 && Math.round(d.getBoundingClientRect().height) === 70;
    }).length,
  );
  expect(previewCount).toBe(0);
  await popover.getByLabel('Type to search for an emoji').fill(search);
  await popover.locator(`button[data-unified="${unified}"]`).click();
}

// Full setup for a scoring test: seed a game, open a session, start it with a
// joined player, and return every handle plus the unique team name.
async function setupActiveGame(
  browser: { newContext: (o?: object) => Promise<BrowserContext> },
  request: APIRequestContext,
  prefix: string,
) {
  const seeded = await seedStartableGame(request, prefix);
  const { sessionId, modId, modToken } = await createSession(request, `e2e-session-${prefix}`, seeded.gameId);
  // The mod page logs into the editor (dev-mode mock token) so the hot-edit
  // modal can load the user's categories (ticket #180).
  const { context: modContext, page: modPage } = await openModLobby(browser, sessionId, modId, modToken, DEV_USER);
  const { context: playerContext, page: playerPage, playerId } = await joinPlayer(
    browser,
    sessionId,
    `Team ${prefix}`,
    `Player ${prefix}`,
  );
  await modPage.locator('.start-button').click();
  await expect(modPage.locator('.active-game')).toBeVisible({ timeout: 30000 });
  await expect(playerPage.locator('.active-game')).toBeVisible({ timeout: 30000 });
  return {
    seeded,
    sessionId,
    modId,
    modToken,
    modContext,
    modPage,
    playerContext,
    playerPage,
    playerId,
    teamName: `Team ${prefix}`,
  };
}

// Seed a two-round game where every question has a distinct category, so the
// category grid can visibly track the active question across navigation.
async function seedNavGame(request: APIRequestContext, prefix: string) {
  const q1 = await createQuestion(request, `cat-a-${prefix}`, `R1Q1 ${prefix}`, 'A1');
  const q2 = await createQuestion(request, `cat-b-${prefix}`, `R1Q2 ${prefix}`, 'A2');
  const q3 = await createQuestion(request, `cat-c-${prefix}`, `R2Q1 ${prefix}`, 'A3');
  const q4 = await createQuestion(request, `cat-d-${prefix}`, `R2Q2 ${prefix}`, 'A4');
  const r1 = await createRound(request, `round-one-${prefix}`, [q1, q2], [100, 200]);
  const r2 = await createRound(request, `round-two-${prefix}`, [q3, q4], [100, 200]);
  const res = await request.post('/editor/game', {
    headers: { 'borttrivia-token': token },
    data: {
      name: `e2e-game-${prefix}`,
      rounds: [r1, r2],
      round_names: { [r1]: `round-one-${prefix}`, [r2]: `round-two-${prefix}` },
    },
  });
  expect(res.ok()).toBeTruthy();
  const gameId = (await res.json()).id;
  return { gameId, roundIds: [r1, r2], qids: [q1, q2, q3, q4] };
}

test.describe('gameplay scoring, scoreboard & statuses', () => {
  test('a correct answer pushes to the scoreboard for all actors and the player status turns green', async ({
    browser,
    request,
  }) => {
    test.setTimeout(90000);
    const prefix = unique();
    const g = await setupActiveGame(browser, request, prefix);

    // Player has not answered yet -> grey "not answered" status.
    await expect(g.playerPage.locator('.player-status-bar .anticon-minus')).toBeVisible({ timeout: 30000 });

    // Player answers the first question (wager 100).
    await answerQuestion(g.playerPage, 100, 'First answer');
    // Player status flips to "answered" (yellow/check).
    await expect(g.playerPage.locator('.player-status-bar .anticon-check')).toBeVisible({ timeout: 30000 });

    // Mod marks the answer correct and scores it.
    await scoreCurrentQuestion(g.modPage, true);

    // Scoreboard updates for the mod...
    await expect(
      g.modPage.locator('.scoreboard .ant-card').filter({ hasText: g.teamName }),
    ).toContainText('100', { timeout: 30000 });
    // ...and for the player.
    await expect(
      g.playerPage.locator('.scoreboard .ant-card').filter({ hasText: g.teamName }),
    ).toContainText('100', { timeout: 30000 });

    // Player status turns green (correct) after scoring.
    await expect(g.playerPage.locator('.player-status-bar .anticon-check-square')).toBeVisible({
      timeout: 30000,
    });

    await g.playerContext.close();
    await g.modContext.close();
    await cleanup(request, g.seeded, { sessionId: g.sessionId, modId: g.modId, modToken: g.modToken, playerIds: [g.playerId] });
  });

  test('an incorrect answer turns the player status red and awards no points', async ({ browser, request }) => {
    test.setTimeout(90000);
    const prefix = unique();
    const g = await setupActiveGame(browser, request, prefix);

    // Player answers the first question (wager 200).
    await answerQuestion(g.playerPage, 200, 'Wrong answer');
    await expect(g.playerPage.locator('.player-status-bar .anticon-check')).toBeVisible({ timeout: 30000 });

    // Mod marks the answer incorrect and scores it.
    await scoreCurrentQuestion(g.modPage, false);

    // Player status turns red (incorrect) after scoring.
    await expect(g.playerPage.locator('.player-status-bar .anticon-close-square')).toBeVisible({
      timeout: 30000,
    });

    // No points awarded: the scoreboard stays 0 for both actors.
    await expect(
      g.modPage.locator('.scoreboard .ant-card').filter({ hasText: g.teamName }),
    ).toContainText('0', { timeout: 30000 });
    await expect(
      g.playerPage.locator('.scoreboard .ant-card').filter({ hasText: g.teamName }),
    ).toContainText('0', { timeout: 30000 });

    await g.playerContext.close();
    await g.modContext.close();
    await cleanup(request, g.seeded, { sessionId: g.sessionId, modId: g.modId, modToken: g.modToken, playerIds: [g.playerId] });
  });

  test('the scorer clears between questions (regression #7/#8) and scores accumulate', async ({
    browser,
    request,
  }) => {
    test.setTimeout(120000);
    const prefix = unique();
    const g = await setupActiveGame(browser, request, prefix);

    // Round 1: correct answer worth 100.
    await answerQuestion(g.playerPage, 100, 'First answer');
    await scoreCurrentQuestion(g.modPage, true);
    await expect(
      g.modPage.locator('.scoreboard .ant-card').filter({ hasText: g.teamName }),
    ).toContainText('100', { timeout: 30000 });

    // Mod advances to the second question.
    await g.modPage.getByRole('button', { name: 'Next Question', exact: true }).click();
    await expect(g.modPage.locator('.active-question-box')).toContainText(`Second question ${prefix}`, {
      timeout: 30000,
    });

    // The player answers the new question (only wager 200 remains available).
    await answerQuestion(g.playerPage, 200, 'Second answer');

    // Regression guard: the previous question's marks were cleared, so even
    // though the new answer is loaded, the Score button stays disabled.
    const scorer = g.modPage.locator('.player-scorer');
    await expect(scorer.locator('button:has(.anticon-check)')).toBeVisible({ timeout: 30000 });
    await expect(
      g.modPage.locator('.game-control-card').getByRole('button', { name: 'Score', exact: true }),
    ).toBeDisabled();

    // Score the second question correct for 200 -> total 300.
    await scoreCurrentQuestion(g.modPage, true);
    await expect(
      g.modPage.locator('.scoreboard .ant-card').filter({ hasText: g.teamName }),
    ).toContainText('300', { timeout: 30000 });

    await g.playerContext.close();
    await g.modContext.close();
    await cleanup(request, g.seeded, { sessionId: g.sessionId, modId: g.modId, modToken: g.modToken, playerIds: [g.playerId] });
  });

  test('emoji reactions: players and mod add, modify and remove reactions on a scored answer', async ({
    browser,
    request,
  }) => {
    test.setTimeout(120000);
    const prefix = unique();
    const g = await setupActiveGame(browser, request, prefix);

    // Reactions only exist once the question is scored: neither the player's
    // status bar nor the mod's scorer renders the control before that.
    await expect(g.playerPage.locator('.reaction-host')).toHaveCount(0);
    await expect(g.modPage.locator('.reaction-host')).toHaveCount(0);

    await answerQuestion(g.playerPage, 100, 'First answer');
    await scoreCurrentQuestion(g.modPage, true);
    await expect(g.playerPage.locator('.player-status-bar .anticon-check-square')).toBeVisible({
      timeout: 30000,
    });

    // The player adds a 👍 reaction on their team's answer card. The mod's
    // own card has no answer, so exactly one control exists per page.
    const playerControl = g.playerPage.locator('.player-status-bar .reaction-host');
    await expect(playerControl).toHaveCount(1, { timeout: 30000 });

    // Spacing: the "+" button is a flex sibling of the answer inside the answer
    // box, so it sits beside the answer — vertically centered on it, inset from
    // the card's right edge, and never overlapping the answer text — without
    // costing the answer a line. Anchoring it to the card instead centered it
    // on the title row and let it land on the answer text.
    //
    // `.reaction-host` is the Card element itself, so the host's box is the
    // card's box; the card height is the tell for the answer having wrapped.
    const expectAddBesideAnswer = async (control: Locator, cardHeightLimit: number) => {
        const add = await control.locator('.reaction-add').boundingBox();
        const answer = await control.locator('.reaction-anchor > :first-child').boundingBox();
        const card = await control.boundingBox();
        expect(add).not.toBeNull();
        expect(answer).not.toBeNull();
        expect(card).not.toBeNull();
        if (!add || !answer || !card) return;
        expect(Math.abs((add.y + add.height / 2) - (answer.y + answer.height / 2))).toBeLessThan(2);
        expect(add.x).toBeGreaterThanOrEqual(answer.x + answer.width);
        expect(card.x + card.width - (add.x + add.width)).toBeGreaterThanOrEqual(6);
        expect(card.height).toBeLessThan(cardHeightLimit);
    };
    await expectAddBesideAnswer(playerControl, 150);

    await playerControl.locator('.reaction-add-button').click();
    await pickEmoji(g.playerPage, 'thumbs up', '1f44d');
    await expect(playerControl.locator('.reaction-chip.mine').filter({ hasText: '👍' })).toContainText('1', {
      timeout: 30000,
    });

    // The reaction appears on the mod's page after the session-state refetch.
    const modControl = g.modPage.locator('.player-scorer .reaction-host');
    await expect(modControl).toHaveCount(1, { timeout: 30000 });
    await expect(modControl.locator('.reaction-chip').filter({ hasText: '👍' })).toContainText('1', {
      timeout: 30000,
    });

    // The moderator's scorer card is the narrow one, and the one where the
    // button clipped the answer text — same check there guards the regression.
    await expectAddBesideAnswer(modControl, 150);

    // The mod (also a player) adds their own ❤️ reaction.
    await modControl.locator('.reaction-add-button').click();
    await pickEmoji(g.modPage, 'red heart', '2764-fe0f');
    await expect(modControl.locator('.reaction-chip.mine').filter({ hasText: '❤️' })).toContainText('1', {
      timeout: 30000,
    });

    // The player modifies their reaction from 👍 to 😂.
    await playerControl.locator('.reaction-add-button').click();
    await pickEmoji(g.playerPage, 'face with tears of joy', '1f602');
    await expect(playerControl.locator('.reaction-chip.mine').filter({ hasText: '😂' })).toContainText('1', {
      timeout: 30000,
    });
    await expect(playerControl.locator('.reaction-chip').filter({ hasText: '👍' })).toHaveCount(0, {
      timeout: 30000,
    });

    // Tapping the highlighted chip removes the player's reaction; the mod's
    // ❤️ remains.
    await playerControl.locator('.reaction-chip.mine').click();
    await expect(playerControl.locator('.reaction-chip')).toHaveCount(1, { timeout: 30000 });
    await expect(playerControl.locator('.reaction-chip').filter({ hasText: '😂' })).toHaveCount(0);

    // Quick-react: the player taps the *mod's* ❤️ sticker (the only one left,
    // not theirs) and the same emoji is reacted for the player's own team —
    // the sticker becomes the player's and its count goes 1 -> 2.
    const modHeart = playerControl.locator('.reaction-chip').filter({ hasText: '❤️' });
    await expect(modHeart).toHaveCount(1, { timeout: 30000 });
    await expect(modHeart).not.toHaveClass(/mine/);
    await expect(modHeart).toContainText('1');
    await modHeart.click();
    await expect(playerControl.locator('.reaction-chip.mine').filter({ hasText: '❤️' })).toContainText('2', {
      timeout: 30000,
    });

    // The mod sees the shared count, and it stays *their* sticker on their side.
    await expect(modControl.locator('.reaction-chip.mine').filter({ hasText: '❤️' })).toContainText('2', {
      timeout: 30000,
    });

    // Tapping it again now removes the player's copy (the sticker is theirs),
    // leaving only the mod's ❤️.
    await playerControl.locator('.reaction-chip.mine').filter({ hasText: '❤️' }).click();
    await expect(playerControl.locator('.reaction-chip').filter({ hasText: '❤️' })).toContainText('1', {
      timeout: 30000,
    });
    await expect(playerControl.locator('.reaction-chip.mine')).toHaveCount(0, { timeout: 30000 });

    await g.playerContext.close();
    await g.modContext.close();
    await cleanup(request, g.seeded, { sessionId: g.sessionId, modId: g.modId, modToken: g.modToken, playerIds: [g.playerId] });
  });

  // Ticket #293: reactions on the question itself, available while the question
  // is live (before and after scoring), independent of the per-answer
  // reactions. The player and the mod each react; the other side sees the
  // counts after the session-state refetch; tapping the highlighted chip
  // removes the player's own reaction; and the reaction survives scoring.
  test('question reactions: react to the live question before scoring, toggle off, and survive scoring', async ({
    browser,
    request,
  }) => {
    test.setTimeout(120000);
    const prefix = unique();
    const g = await setupActiveGame(browser, request, prefix);

    // The question reaction strip is on the question card for both the player
    // and the mod, and it is available BEFORE the question is scored (unlike
    // the per-answer reactions).
    const playerReactions = g.playerPage.locator('.question-reactions');
    const modReactions = g.modPage.locator('.question-reactions');
    await expect(playerReactions).toBeVisible({ timeout: 30000 });
    await expect(modReactions).toBeVisible({ timeout: 30000 });

    // The player reacts 👍 to the live question.
    await playerReactions.locator('.reaction-add-button').click();
    await pickEmoji(g.playerPage, 'thumbs up', '1f44d');
    await expect(playerReactions.locator('.reaction-chip.mine').filter({ hasText: '👍' })).toContainText('1', {
      timeout: 30000,
    });

    // The mod sees the count after the session-state refetch.
    await expect(modReactions.locator('.reaction-chip').filter({ hasText: '👍' })).toContainText('1', {
      timeout: 30000,
    });

    // The mod reacts 😂 too.
    await modReactions.locator('.reaction-add-button').click();
    await pickEmoji(g.modPage, 'face with tears of joy', '1f602');
    await expect(modReactions.locator('.reaction-chip.mine').filter({ hasText: '😂' })).toContainText('1', {
      timeout: 30000,
    });

    // Both counts are visible on the player's page.
    await expect(playerReactions.locator('.reaction-chip').filter({ hasText: '👍' })).toContainText('1');
    await expect(playerReactions.locator('.reaction-chip').filter({ hasText: '😂' })).toContainText('1');

    // Tapping the highlighted chip removes the player's own reaction; the mod's
    // 😂 remains.
    await playerReactions.locator('.reaction-chip.mine').filter({ hasText: '👍' }).click();
    await expect(playerReactions.locator('.reaction-chip').filter({ hasText: '👍' })).toHaveCount(0, {
      timeout: 30000,
    });
    await expect(playerReactions.locator('.reaction-chip').filter({ hasText: '😂' })).toContainText('1');

    // The mod's question reaction survives scoring, and the question strip
    // coexists with the per-answer reaction controls.
    await answerQuestion(g.playerPage, 100, 'First answer');
    await scoreCurrentQuestion(g.modPage, true);
    await expect(modReactions.locator('.reaction-chip').filter({ hasText: '😂' })).toContainText('1', {
      timeout: 30000,
    });

    await g.playerContext.close();
    await g.modContext.close();
    await cleanup(request, g.seeded, { sessionId: g.sessionId, modId: g.modId, modToken: g.modToken, playerIds: [g.playerId] });
  });

  // Ticket #239: the score graph modal (opened from the scoreboard title
  // button) renders the chart + legend, tracks the live game while it stays
  // open, and dismisses with the scoreboard still updating behind it.
  //
  // The graph is opened on the PLAYER's page: an open antd modal's wrap
  // swallows clicks on its own page, so the actor that keeps driving (the mod,
  // advancing and scoring) must stay modal-free while the player's graph
  // refetches on the session-state changes.
  test('the score graph modal opens, tracks a scored question while open, and dismisses with the scoreboard live', async ({
    browser,
    request,
  }) => {
    test.setTimeout(120000);
    const prefix = unique();
    const g = await setupActiveGame(browser, request, prefix);

    // Score the first question (100).
    await answerQuestion(g.playerPage, 100, 'First answer');
    await scoreCurrentQuestion(g.modPage, true);
    await expect(
      g.modPage.locator('.scoreboard .ant-card').filter({ hasText: g.teamName }),
    ).toContainText('100', { timeout: 30000 });

    // Advance to the second question and have the player answer it before the
    // graph opens, so the player's answer card is not behind the modal.
    await g.modPage.getByRole('button', { name: 'Next Question', exact: true }).click();
    await expect(g.playerPage.locator('.active-question-box')).toContainText(`Second question ${prefix}`, {
      timeout: 30000,
    });
    await answerQuestion(g.playerPage, 200, 'Second answer');

    // Open the score graph from the scoreboard's title button.
    await g.playerPage.getByRole('button', { name: 'Show score graph' }).click();
    const modal = g.playerPage.locator('.score-graph-modal');
    await expect(modal).toBeVisible({ timeout: 30000 });
    await expect(modal).toContainText('Score progression');

    // The chart (stable .score-chart class — no SVG internals) draws the
    // team's line over the two reached questions, and the legend lists the
    // team with its running total (Q2 not scored yet, so it stays flat at 100).
    await expect(modal.locator('.score-chart')).toBeVisible({ timeout: 30000 });
    await expect(modal.locator('.score-chart .score-chart-line')).toHaveCount(1);
    const legendRow = modal.locator('.score-graph-legend-row').filter({ hasText: g.teamName });
    await expect(legendRow).toBeVisible();
    await expect(legendRow).toContainText('100');

    // Score the second question (200) on the mod's page: the still-open graph
    // refetches on the session-state change and the legend total moves to 300.
    await scoreCurrentQuestion(g.modPage, true);
    await expect(legendRow).toContainText('300', { timeout: 30000 });

    // Ticket #240: export the graph as a PNG. The button is in the modal
    // footer and only appears once there is a chart to export.
    const exportButton = modal.getByRole('button', { name: /Export PNG/ });
    await expect(exportButton).toBeVisible();

    // Capture the chart's own viewBox so the assertions below can check the
    // raster scale and the legend band without hardcoding chartSize()'s math.
    const chartBox = await modal.locator('.score-chart').evaluate(el => {
      const box = (el as SVGSVGElement).viewBox.baseVal;
      return { width: box.width, height: box.height };
    });
    expect(chartBox.width).toBeGreaterThan(0);

    const [download] = await Promise.all([
      g.playerPage.waitForEvent('download'),
      exportButton.click(),
    ]);
    // Named from the session, per the ticket ("trivia-<session-name>.png").
    expect(download.suggestedFilename()).toBe(`trivia-e2e-session-${prefix}.png`);

    const pngPath = await download.path();
    expect(pngPath).toBeTruthy();
    const png = decodePng(await fs.promises.readFile(pngPath!));

    // 2x for retina...
    expect(png.width).toBe(chartBox.width * 2);
    // ...taller than the chart alone, because the legend is appended below it.
    expect(png.height).toBeGreaterThan(chartBox.height * 2);

    // White background: the corners and the very top edge are outside the plot.
    expect(png.pixel(0, 0)).toEqual([255, 255, 255]);
    expect(png.pixel(png.width - 1, 0)).toEqual([255, 255, 255]);

    // The plot and the legend band both carry ink, so neither is a blank
    // region of the canvas.
    const plotInk = png.countInk(0, 0, png.width, chartBox.height * 2);
    const legendInk = png.countInk(0, chartBox.height * 2, png.width, png.height);
    expect(plotInk).toBeGreaterThan(50);
    expect(legendInk).toBeGreaterThan(50);

    // "Includes the legend" means its text actually rasterized, not just the
    // color dot and the rule above it. The rule is a full-width hairline near
    // the top of the band and the dot sits at the left edge, so sampling the
    // lower-middle of the band — below the rule, right of the dot — isolates
    // the team name and its total.
    const bandTop = chartBox.height * 2;
    const bandH = png.height - bandTop;
    const textInk = png.countInk(48, bandTop + bandH * 0.35, png.width, png.height);
    expect(textInk).toBeGreaterThan(20);

    // The scoreboard behind the open modal updated too...
    await expect(
      g.playerPage.locator('.scoreboard .ant-card').filter({ hasText: g.teamName }),
    ).toContainText('300', { timeout: 30000 });

    // ...and the modal dismisses cleanly, leaving the live scoreboard visible.
    await modal.locator('.ant-modal-close').click();
    await expect(modal).not.toBeVisible();
    await expect(
      g.playerPage.locator('.scoreboard .ant-card').filter({ hasText: g.teamName }),
    ).toContainText('300');

    await g.playerContext.close();
    await g.modContext.close();
    await cleanup(request, g.seeded, { sessionId: g.sessionId, modId: g.modId, modToken: g.modToken, playerIds: [g.playerId] });
  });

  // The score-graph team colors have to be tellable apart, not merely different
  // hex values. The original palette walked the hue wheel in rank order, so the
  // leader and runner-up got adjacent hues: red #a8071a vs volcano #ad2e24 is
  // ΔE 8.8, which reads as one color in two lights. TEAM_COLORS is now ordered
  // by measured distinctness, and this asserts the separation survives to the
  // browser instead of trusting the palette comment.
  test('score graph assigns teams colors far enough apart to tell apart', async ({
    browser,
    request,
  }) => {
    test.setTimeout(120000);
    const prefix = unique();
    const seeded = await seedStartableGame(request, prefix);
    const { sessionId, modId, modToken } = await createSession(request, `e2e-session-${prefix}`, seeded.gameId);

    const { context: modContext, page: modPage } = await openModLobby(browser, sessionId, modId, modToken, DEV_USER);
    // "Team N " is 7 chars and the prefix is 13, so each name is exactly 20 —
    // the maxLength ShortTextWithPopover truncates *above*. A longer name would
    // render as "Charlie 17884060…" in the scorer card and no filter on the
    // full name could find it.
    const teamNames = [1, 2, 3, 4].map(n => `Team ${n} ${prefix}`);
    const joined = [];
    for (const name of teamNames) {
      joined.push(await joinPlayer(browser, sessionId, name, name.replace('Team', 'Player')));
    }

    await modPage.locator('.start-button').click();
    await expect(modPage.locator('.active-game')).toBeVisible({ timeout: 30000 });
    for (const p of joined) {
      await expect(p.page.locator('.active-game')).toBeVisible({ timeout: 30000 });
    }

    // One scored question is enough to put every team on the graph.
    for (const p of joined) {
      await answerQuestion(p.page, 100, `answer from ${p.playerId}`);
    }
    await scoreCurrentQuestion(modPage, true, teamNames);

    // A second question, so each series has two points and ScoreChart draws a
    // polyline rather than a lone dot (it skips the line when there is only one
    // point — see the `points > 1` guard).
    await modPage.getByRole('button', { name: 'Next Question', exact: true }).click();
    for (const p of joined) {
      await answerQuestion(p.page, 200, `second answer from ${p.playerId}`);
    }
    await scoreCurrentQuestion(modPage, true, teamNames);

    // Open the graph on the first player's page.
    await joined[0].page.getByRole('button', { name: 'Show score graph' }).click();
    const modal = joined[0].page.locator('.score-graph-modal');
    await expect(modal).toBeVisible({ timeout: 30000 });
    await expect(modal.locator('.score-graph-legend-row')).toHaveCount(teamNames.length, { timeout: 30000 });

    // The legend dot carries the team's exact line color, so it is the cleanest
    // read of the assignment (a polyline can be overdrawn by another line).
    const dots = await modal.locator('.score-graph-legend-dot').evaluateAll(els =>
      els.map(el => getComputedStyle(el).backgroundColor),
    );
    expect(dots).toHaveLength(teamNames.length);
    expect(new Set(dots).size).toBe(teamNames.length);

    // Pairwise perceptual distance, not string inequality.
    for (let i = 0; i < dots.length; i++) {
      for (let j = i + 1; j < dots.length; j++) {
        const d = deltaE76(parseRgb(dots[i]), parseRgb(dots[j]));
        expect(d, `${dots[i]} vs ${dots[j]} should be visually distinct`).toBeGreaterThanOrEqual(25);
      }
    }

    // The chart strokes agree with the legend, so the lines themselves — not
    // just the key — are the distinct colors.
    const lines = modal.locator('.score-chart .score-chart-line');
    await expect(lines).toHaveCount(teamNames.length, { timeout: 30000 });
    const strokes = await lines.evaluateAll(els => els.map(el => el.getAttribute('stroke')));
    expect(new Set(strokes.map(s => s?.toLowerCase())).size).toBe(teamNames.length);

    for (const p of joined) await p.context.close();
    await modContext.close();
    await cleanup(request, seeded, {
      sessionId,
      modId,
      modToken,
      playerIds: joined.map(p => p.playerId),
    });
  });
});

// --- Ticket #112: navigation, hot-edit, spectator & edge cases ------------

test.describe('gameplay navigation, hot-edit, spectator & edge cases', () => {
  test('mod navigates next/previous question and next round; the category grid tracks the active question', async ({
    browser,
    request,
  }) => {
    test.setTimeout(120000);
    const prefix = unique();
    const seeded = await seedNavGame(request, prefix);
    const { sessionId, modId, modToken } = await createSession(request, `e2e-session-${prefix}`, seeded.gameId);

    const { context: modContext, page: modPage } = await openModLobby(browser, sessionId, modId, modToken);
    await modPage.locator('.start-button').click();
    await expect(modPage.locator('.active-game')).toBeVisible({ timeout: 30000 });

    // Round 1, question 1: grid shows two categories with cat-a active.
    // Every tile must show a category NAME, including the not-yet-visited ones:
    // only the active question has a session_question snapshot, so before the
    // round's categories were resolved server-side the un-visited tiles rendered
    // the raw category UUID (the active one looked fine, which hid the bug).
    await expect(modPage.locator('.active-question-box')).toContainText(`R1Q1 ${prefix}`, { timeout: 30000 });
    await expect(modPage.locator('.round-category')).toHaveCount(2);
    await expect(modPage.locator('.round-category')).toHaveText([`cat-a-${prefix}`, `cat-b-${prefix}`]);
    await expect(modPage.locator('.round-category.active')).toHaveText(`cat-a-${prefix}`);

    // Next question -> R1Q2, and the grid tracks cat-b.
    await modPage.getByRole('button', { name: 'Next Question', exact: true }).click();
    await expect(modPage.locator('.active-question-box')).toContainText(`R1Q2 ${prefix}`, { timeout: 30000 });
    await expect(modPage.locator('.round-category.active')).toHaveText(`cat-b-${prefix}`);

    // Previous question -> back to R1Q1.
    await modPage.getByRole('button', { name: 'Previous Question', exact: true }).click();
    await expect(modPage.locator('.active-question-box')).toContainText(`R1Q1 ${prefix}`, { timeout: 30000 });
    await expect(modPage.locator('.round-category.active')).toHaveText(`cat-a-${prefix}`);

    // On R1Q2 (last of round 1) "Next Round" appears; it moves to R2Q1.
    await modPage.getByRole('button', { name: 'Next Question', exact: true }).click();
    await expect(modPage.locator('.active-question-box')).toContainText(`R1Q2 ${prefix}`, { timeout: 30000 });
    await modPage.getByRole('button', { name: 'Next Round', exact: true }).click();
    await expect(modPage.locator('.active-question-box')).toContainText(`R2Q1 ${prefix}`, { timeout: 30000 });
    await expect(modPage.locator('.round-category')).toHaveCount(2);
    await expect(modPage.locator('.round-category')).toHaveText([`cat-c-${prefix}`, `cat-d-${prefix}`]);
    await expect(modPage.locator('.round-category.active')).toHaveText(`cat-c-${prefix}`);
    // Round name reflects round two.
    await expect(modPage.locator('.ant-breadcrumb')).toContainText(`round-two-${prefix}`);

    await modContext.close();
    await cleanup(request, seeded, { sessionId, modId, modToken });
  });

  // The hot-edit modal rewrites the session snapshot mid-game. It needs the
  // category selector (ticket #180), so the mod page is logged into the
  // editor (dev-mode mock token) to load the user's categories.
  test('mod hot-edits the question text and round name mid-session and players see the change', async ({
    browser,
    request,
  }) => {
    test.setTimeout(120000);
    const prefix = unique();
    const g = await setupActiveGame(browser, request, prefix);

    // Mod opens the question editor and rewrites the question text.
    const questionEdit = g.modPage.locator('.active-game .ant-card .anticon-edit').last();
    await questionEdit.click();
    const qModal = g.modPage.locator('.ant-modal');
    const newQuestion = `Hot-edited question ${prefix}`;
    await qModal.locator('textarea[placeholder="Question"]').fill(newQuestion);
    await qModal.getByRole('button', { name: 'Update', exact: true }).click();

    // The player sees the edited question text.
    await expect(g.playerPage.locator('.active-question-box')).toContainText(newQuestion, { timeout: 30000 });

    // Mod renames the round via the inline round-name editor.
    await g.modPage.locator('.ant-breadcrumb .anticon-edit').click();
    const newRoundName = `Renamed round ${prefix}`;
    const roundInput = g.modPage.locator('input[placeholder="Round name"]');
    await expect(roundInput).toBeVisible();
    await roundInput.fill(newRoundName);
    await roundInput.press('Enter');

    // The player sees the new round name in the breadcrumb.
    await expect(g.playerPage.locator('.ant-breadcrumb')).toContainText(newRoundName, { timeout: 30000 });

    await g.playerContext.close();
    await g.modContext.close();
    await cleanup(request, g.seeded, { sessionId: g.sessionId, modId: g.modId, modToken: g.modToken, playerIds: [g.playerId] });
  });

  // Ticket #184: the mod page is anonymous, so the hot-edit modal cannot load
  // the user's categories (/editor/categories 401s). Update must stay enabled
  // for the text edit, and saving must preserve the category instead of
  // clearing it.
  test('mod hot-edits the question text on an anonymous mod page; the category is preserved', async ({
    browser,
    request,
  }) => {
    test.setTimeout(120000);
    const prefix = unique();
    const seeded = await seedStartableGame(request, prefix);
    const { sessionId, modId, modToken } = await createSession(request, `e2e-session-${prefix}`, seeded.gameId);

    // NO mockUser: the mod page is anonymous, so categories never load.
    const { context: modContext, page: modPage } = await openModLobby(browser, sessionId, modId, modToken);
    await modPage.locator('.start-button').click();
    await expect(modPage.locator('.active-game')).toBeVisible({ timeout: 30000 });
    await expect(modPage.locator('.ant-breadcrumb')).toContainText(`e2e-cat-${prefix}`, { timeout: 30000 });

    // The modal explains that the category can't be changed here, but Update
    // is enabled for the text edit.
    await modPage.locator('.active-game .ant-card .anticon-edit').last().click();
    const qModal = modPage.locator('.ant-modal');
    await expect(qModal).toContainText('unchanged');
    const updateButton = qModal.getByRole('button', { name: 'Update', exact: true });
    await expect(updateButton).toBeEnabled();

    const newQuestion = `Hot-edited anonymously ${prefix}`;
    await qModal.locator('textarea[placeholder="Question"]').fill(newQuestion);
    await updateButton.click();

    // The edited text shows, and the category name survived the save.
    await expect(modPage.locator('.active-question-box')).toContainText(newQuestion, { timeout: 30000 });
    await expect(modPage.locator('.ant-breadcrumb')).toContainText(`e2e-cat-${prefix}`);

    await modContext.close();
    await cleanup(request, seeded, { sessionId, modId, modToken });
  });

  // Ticket #184: a question with NO category must still be hot-editable —
  // Update used to be dead because the category never resolves.
  test('mod hot-edits a question that has no category', async ({ browser, request }) => {
    test.setTimeout(120000);
    const prefix = unique();
    const q1 = await createNoCategoryQuestion(request, `No-category question ${prefix}`, 'Answer one');
    const q2 = await createNoCategoryQuestion(request, `Second question ${prefix}`, 'Answer two');
    const roundId = await createRound(request, `e2e-round-${prefix}`, [q1, q2], [100, 200]);
    const res = await request.post('/editor/game', {
      headers: { 'borttrivia-token': token },
      data: { name: `e2e-game-${prefix}`, rounds: [roundId], round_names: { [roundId]: `e2e-round-${prefix}` } },
    });
    expect(res.ok()).toBeTruthy();
    const gameId = (await res.json()).id;
    const seeded = { gameId, roundId, qids: [q1, q2] };

    const { sessionId, modId, modToken } = await createSession(request, `e2e-session-${prefix}`, gameId);
    const { context: modContext, page: modPage } = await openModLobby(browser, sessionId, modId, modToken);
    await modPage.locator('.start-button').click();
    await expect(modPage.locator('.active-game')).toBeVisible({ timeout: 30000 });

    await modPage.locator('.active-game .ant-card .anticon-edit').last().click();
    const qModal = modPage.locator('.ant-modal');
    const updateButton = qModal.getByRole('button', { name: 'Update', exact: true });
    await expect(updateButton).toBeEnabled();

    const newQuestion = `Hot-edited no-category ${prefix}`;
    await qModal.locator('textarea[placeholder="Question"]').fill(newQuestion);
    await updateButton.click();
    await expect(modPage.locator('.active-question-box')).toContainText(newQuestion, { timeout: 30000 });

    await modContext.close();
    await cleanup(request, seeded, { sessionId, modId, modToken });
  });

  test('a spectator context (no player_id) sees the game without the answer/wager UI', async ({
    browser,
    request,
  }) => {
    test.setTimeout(90000);
    const prefix = unique();
    const seeded = await seedStartableGame(request, prefix);
    const { sessionId, modId, modToken } = await createSession(request, `e2e-session-${prefix}`, seeded.gameId);

    const { context: modContext, page: modPage } = await openModLobby(browser, sessionId, modId, modToken);
    await modPage.locator('.start-button').click();
    await expect(modPage.locator('.active-game')).toBeVisible({ timeout: 30000 });

    // A spectator opens the session URL with NO player_id.
    const specContext = await browser.newContext({ baseURL: BASE_URL });
    const specPage = await specContext.newPage();
    await specPage.goto(`/?session_id=${sessionId}`);

    // The spectator sees the active game and the current question text...
    await expect(specPage.locator('.active-game')).toBeVisible({ timeout: 30000 });
    await expect(specPage.locator('.active-question-box')).toContainText(`First question ${prefix}`, {
      timeout: 30000,
    });

    // ...but no answer input and no wager UI.
    await expect(specPage.locator('textarea[placeholder="Your answer"]')).toHaveCount(0);
    await expect(specPage.locator('.ant-radio-button-wrapper')).toHaveCount(0);

    await specContext.close();
    await modContext.close();
    await cleanup(request, seeded, { sessionId, modId, modToken });
  });

  test('a player answers the current question after the mod advanced, and cannot submit after scoring', async ({
    browser,
    request,
  }) => {
    test.setTimeout(120000);
    const prefix = unique();
    const g = await setupActiveGame(browser, request, prefix);

    // The mod advances past the first question; the already-joined player can
    // still answer the current (second) question mid-session. (The server
    // rejects brand-new joins after start, so this is the supported form.)
    await g.modPage.getByRole('button', { name: 'Next Question', exact: true }).click();
    await expect(g.playerPage.locator('.active-question-box')).toContainText(`Second question ${prefix}`, {
      timeout: 30000,
    });

    await answerQuestion(g.playerPage, 200, 'Late answer');
    await expect
      .poll(async () => (await playerAnswers(request, g.sessionId, g.modId, g.modToken, g.playerId, 0, 1)).length)
      .toBe(1);

    // Score the question; wait for the player to observe it scored (green).
    await scoreCurrentQuestion(g.modPage, true);
    await expect(g.playerPage.locator('.player-status-bar .anticon-check-square')).toBeVisible({
      timeout: 30000,
    });

    // After scoring, the answer card ignores further input: even after typing
    // new text, the submit ("Update") button stays disabled.
    const card = playerAnswerCard(g.playerPage);
    await card.locator('textarea[placeholder="Your answer"]').fill('Ignored after scoring');
    await expect(card.getByRole('button', { name: 'Update', exact: true })).toBeDisabled();

    await g.playerContext.close();
    await g.modContext.close();
    await cleanup(request, g.seeded, { sessionId: g.sessionId, modId: g.modId, modToken: g.modToken, playerIds: [g.playerId] });
  });

  test('scoring a multiple-choice question bolds the correct answer and marks ✅/❌ options', async ({
    browser,
    request,
  }) => {
    test.setTimeout(90000);
    const prefix = unique();
    const seeded = await seedStartableMCGame(request, prefix);
    const { sessionId, modId, modToken } = await createSession(request, `e2e-session-${prefix}`, seeded.gameId);
    const { context: modContext, page: modPage } = await openModLobby(browser, sessionId, modId, modToken);
    const { context: playerContext, page: playerPage, playerId } = await joinPlayer(
      browser,
      sessionId,
      `Team ${prefix}`,
      `Player ${prefix}`,
    );
    await modPage.locator('.start-button').click();
    await expect(modPage.locator('.active-game')).toBeVisible({ timeout: 30000 });
    await expect(playerPage.locator('.active-game')).toBeVisible({ timeout: 30000 });

    // Pre-score: the options render as a plain list (no ✅/❌ yet).
    const modBox = modPage.locator('.active-question-box');
    await expect(modBox.locator('li').first()).not.toContainText('❌', { timeout: 30000 });

    // The player picks the correct option (a Radio, not the freeform textarea)
    // and submits with a wager.
    const card = playerPage.locator('.ant-card').filter({
      has: playerPage.getByRole('button', { name: 'Answer', exact: true }),
    });
    await expect(card.locator('.ant-radio-wrapper').filter({ hasText: 'Answer C' })).toBeVisible({ timeout: 30000 });
    await card.locator('.ant-radio-wrapper').filter({ hasText: 'Answer C' }).click();
    await card.locator('.ant-radio-button-wrapper').filter({ hasText: '100' }).click();
    const answerButton = card.getByRole('button', { name: 'Answer', exact: true });
    await expect(answerButton).toBeEnabled();
    await answerButton.click();

    // Wait for the player's answer to be recorded server-side.
    await expect
      .poll(async () => (await playerAnswers(request, sessionId, modId, modToken, playerId, 0, 0)).length)
      .toBe(1);

    // Multiple choice is auto-scored by the backend, so the mod's scorer has
    // no manual correct/incorrect buttons — the Score button is all that's
    // needed (see PlayerAnswers' !auto_scored guard).
    const scoreButton = modPage.locator('.game-control-card').getByRole('button', { name: 'Score', exact: true });
    await expect(scoreButton).toBeEnabled({ timeout: 30000 });
    await scoreButton.click();

    // The scored question box marks the correct option ✅ (bold) and the other
    // options ❌, for both the mod and the player (ticket #160).
    const correctOption = (box: ReturnType<Page['locator']>) =>
      box.locator('li').filter({ hasText: 'Answer C' });
    await expect(correctOption(modBox)).toContainText('✅', { timeout: 30000 });
    await expect(modBox.locator('li').filter({ hasText: 'Answer A' })).toContainText('❌');
    await expect(modBox.locator('li').filter({ hasText: 'Answer B' })).toContainText('❌');
    const fontWeight = await correctOption(modBox).evaluate((el) => getComputedStyle(el).fontWeight);
    // Chrome reports the resolved weight as "700" (bold normalizes to numeric).
    expect(['bold', '700']).toContain(fontWeight);

    // The standalone answer line is hidden — the option list already shows the
    // correct answer, so no paragraph duplicates "Answer C".
    await expect(modBox.locator('p').filter({ hasText: 'Answer C' })).toHaveCount(0);

    await expect(correctOption(playerPage.locator('.active-question-box'))).toContainText('✅', {
      timeout: 30000,
    });
    await expect(playerPage.locator('.active-question-box').locator('p').filter({ hasText: 'Answer C' })).toHaveCount(0);

    await playerContext.close();
    await modContext.close();
    await cleanup(request, seeded, { sessionId, modId, modToken, playerIds: [playerId] });
  });

  test('bucketing: a player sorts items into buckets and the answer is auto-scored', async ({
    browser,
    request,
  }) => {
    test.setTimeout(90000);
    const prefix = unique();
    const seeded = await seedStartableBucketingGame(request, prefix);
    const { sessionId, modId, modToken } = await createSession(request, `e2e-session-${prefix}`, seeded.gameId);
    const { context: modContext, page: modPage } = await openModLobby(browser, sessionId, modId, modToken);
    const { context: playerContext, page: playerPage, playerId } = await joinPlayer(
      browser,
      sessionId,
      `Team ${prefix}`,
      `Player ${prefix}`,
    );
    await modPage.locator('.start-button').click();
    await expect(modPage.locator('.active-game')).toBeVisible({ timeout: 30000 });
    await expect(playerPage.locator('.active-game')).toBeVisible({ timeout: 30000 });

    // The mod's question box shows the items and buckets side by side (the
    // buckets are shuffled for players, canonical for the mod).
    const modBox = modPage.locator('.active-question-box');
    await expect(modBox.locator('li').filter({ hasText: 'frog' })).toBeVisible({ timeout: 30000 });
    await expect(modBox.locator('li').filter({ hasText: 'Amphibian' })).toBeVisible();

    // The player's answer card lists each item with a Bucket select.
    const card = playerPage.locator('.ant-card').filter({
      has: playerPage.getByRole('button', { name: 'Answer', exact: true }),
    });
    const itemRows = card.locator('.ant-select');
    await expect(itemRows).toHaveCount(3, { timeout: 30000 });

    // Assign frog -> Amphibian, lion -> Mammal, human -> Mammal. After each
    // selection wait for the antd dropdown to fully close, so the next
    // select never opens while a stale dropdown is still overlapping.
    const pick = async (rowIndex: number, bucket: string) => {
      await itemRows.nth(rowIndex).click();
      const option = playerPage
        .locator('.ant-select-dropdown:visible .ant-select-item-option')
        .filter({ hasText: bucket });
      await expect(option.first()).toBeVisible();
      await option.first().click();
      await expect(playerPage.locator('.ant-select-dropdown:visible')).toHaveCount(0);
    };
    await pick(0, 'Amphibian');
    await pick(1, 'Mammal');
    await pick(2, 'Mammal');

    await card.locator('.ant-radio-button-wrapper').filter({ hasText: '100' }).click();
    const answerButton = card.getByRole('button', { name: 'Answer', exact: true });
    await expect(answerButton).toBeEnabled();
    await answerButton.click();

    // The stored answer is the item -> bucket JSON map.
    await expect
      .poll(async () => (await playerAnswers(request, sessionId, modId, modToken, playerId, 0, 0)).length)
      .toBe(1);
    const submitted = (await playerAnswers(request, sessionId, modId, modToken, playerId, 0, 0))[0].answer;
    expect(JSON.parse(submitted)).toEqual({ frog: 'Amphibian', lion: 'Mammal', human: 'Mammal' });

    // Bucketing is auto-scored by the backend, so the mod's scorer has no
    // manual correct/incorrect buttons — the Score button is all that's needed.
    const scoreButton = modPage.locator('.game-control-card').getByRole('button', { name: 'Score', exact: true });
    await expect(scoreButton).toBeEnabled({ timeout: 30000 });
    await scoreButton.click();

    // The complete correct mapping scores.
    await expect
      .poll(async () => {
        const answers = await playerAnswers(request, sessionId, modId, modToken, playerId, 0, 0);
        return answers[answers.length - 1]?.correct;
      })
      .toBe(true);

    // Once scored, the mod's question box reveals the answer key: the item
    // list is replaced by items tagged with the bucket they belong to (dark
    // tag background, white text — same view as the editor preview's "Show
    // answer").
    await expect(modBox.locator('.ant-tag')).toHaveCount(3, { timeout: 30000 });
    await expect(modBox.locator('li', { hasText: 'frog' }).locator('.ant-tag')).toHaveText('Amphibian');
    await expect(modBox.locator('li', { hasText: 'lion' }).locator('.ant-tag')).toHaveText('Mammal');
    await expect(modBox.locator('li', { hasText: 'human' }).locator('.ant-tag')).toHaveText('Mammal');
    await expect(modBox.locator('li', { hasText: 'frog' }).locator('.ant-tag')).toHaveCSS('color', 'rgb(255, 255, 255)');
    await expect(modBox.locator('li', { hasText: 'frog' }).locator('.ant-tag')).toHaveCSS('background-color', 'rgb(35, 120, 4)'); // #237804 for "Amphibian"

    await playerContext.close();
    await modContext.close();
    await cleanup(request, seeded, { sessionId, modId, modToken, playerIds: [playerId] });
  });

  test('ordering: a player reorders the shuffled items and the answer posts as a JSON array', async ({
    browser,
    request,
  }) => {
    test.setTimeout(90000);
    const prefix = unique();
    const seeded = await seedStartableOrderingGame(request, prefix);
    const { sessionId, modId, modToken } = await createSession(request, `e2e-session-${prefix}`, seeded.gameId);

    const { context: modContext, page: modPage } = await openModLobby(browser, sessionId, modId, modToken);
    const { context: playerContext, page: playerPage, playerId } = await joinPlayer(
      browser,
      sessionId,
      `Team ${prefix}`,
      `Player ${prefix}`,
    );
    await modPage.locator('.start-button').click();
    await expect(modPage.locator('.active-game')).toBeVisible({ timeout: 30000 });
    await expect(playerPage.locator('.active-game')).toBeVisible({ timeout: 30000 });

    // The player's answer card shows the reorder grid, seeded from the
    // (deterministically) shuffled order of the canonical First/Second/Third.
    const card = playerPage.locator('.answer-card');
    const rows = card.locator('.ordered-answer-row');
    await expect(rows).toHaveCount(3, { timeout: 30000 });

    const rowTexts = () => rows.locator('.ordered-answer-text').allTextContents();
    const initial = await rowTexts();
    expect(new Set(initial)).toEqual(new Set(['First', 'Second', 'Third']));

    // Move the second row up: it swaps with the first row (whatever the
    // shuffle produced), and the row that reaches the top loses its (now
    // pointless) up button.
    const movedUp = initial[1];
    await rows.nth(1).getByRole('button', { name: `Move ${movedUp} up` }).click();
    const afterSwap = await rowTexts();
    expect(afterSwap[0]).toBe(movedUp);
    expect(afterSwap[1]).toBe(initial[0]);
    await expect(rows.nth(0).getByRole('button', { name: `Move ${movedUp} up` })).toBeDisabled();
    await expect(rows.nth(0).getByRole('button', { name: `Move ${movedUp} down` })).toBeEnabled();

    // Pick a wager and submit. Ordering questions are a free bet (ticket
    // #311): the wager is a number input, not the round's radio list.
    await card.locator('input[placeholder="Any amount"]').fill('100');
    const answerButton = card.getByRole('button', { name: 'Answer', exact: true });
    await expect(answerButton).toBeEnabled();
    await answerButton.click();

    // The stored answer is the player's final order as a JSON array.
    await expect
      .poll(async () => (await playerAnswers(request, sessionId, modId, modToken, playerId, 0, 0)).length)
      .toBe(1);
    const submitted = (await playerAnswers(request, sessionId, modId, modToken, playerId, 0, 0))[0].answer;
    expect(JSON.parse(submitted)).toEqual(afterSwap);

    // Re-submitting updates the answer: move the last row up, then Update.
    const lastText = ((await rows.nth(2).locator('.ordered-answer-text').textContent()) ?? '').trim();
    await rows.nth(2).getByRole('button', { name: `Move ${lastText} up` }).click();
    const reordered = await rowTexts();
    const updateButton = card.getByRole('button', { name: 'Update', exact: true });
    await expect(updateButton).toBeEnabled();
    await updateButton.click();

    await expect
      .poll(async () => (await playerAnswers(request, sessionId, modId, modToken, playerId, 0, 0)).length)
      .toBe(2);
    const updated = (await playerAnswers(request, sessionId, modId, modToken, playerId, 0, 0))[1].answer;
    expect(JSON.parse(updated)).toEqual(reordered);

    await playerContext.close();
    await modContext.close();
    await cleanup(request, seeded, { sessionId, modId, modToken, playerIds: [playerId] });
  });

  test('ordering: canonical, reversed and wrong orders auto-score correctly', async ({ browser, request }) => {
    test.setTimeout(120000);
    const prefix = unique();
    const seeded = await seedStartableOrderingGame(request, prefix);
    const { sessionId, modId, modToken } = await createSession(request, `e2e-session-${prefix}`, seeded.gameId);

    const { context: modContext, page: modPage } = await openModLobby(browser, sessionId, modId, modToken);
    const p1 = await joinPlayer(browser, sessionId, `Team A ${prefix}`, `Player A ${prefix}`);
    const p2 = await joinPlayer(browser, sessionId, `Team B ${prefix}`, `Player B ${prefix}`);
    const p3 = await joinPlayer(browser, sessionId, `Team C ${prefix}`, `Player C ${prefix}`);

    await modPage.locator('.start-button').click();
    await expect(modPage.locator('.active-game')).toBeVisible({ timeout: 30000 });
    for (const p of [p1, p2, p3]) {
      await expect(p.page.locator('.active-game')).toBeVisible({ timeout: 30000 });
    }

    // Each player reorders the (shuffled) grid to their chosen answer, free-bets
    // a wager (ticket #311: ordering wagers are a number input) and submits:
    // canonical, reversed (accepted per ticket #212) and a wrong order.
    const submit = async (player: { page: Page; playerId: string }, order: string[]) => {
      const card = player.page.locator('.answer-card');
      await reorderGridTo(card, order);
      await card.locator('input[placeholder="Any amount"]').fill('100');
      const answerButton = card.getByRole('button', { name: 'Answer', exact: true });
      await expect(answerButton).toBeEnabled();
      await answerButton.click();

      await expect
        .poll(async () => (await playerAnswers(request, sessionId, modId, modToken, player.playerId, 0, 0)).length)
        .toBe(1);
      const stored = (await playerAnswers(request, sessionId, modId, modToken, player.playerId, 0, 0))[0].answer;
      expect(JSON.parse(stored)).toEqual(order);
    };

    await submit(p1, ['First', 'Second', 'Third']); // canonical
    await submit(p2, ['Third', 'Second', 'First']); // reversed
    await submit(p3, ['Second', 'First', 'Third']); // wrong

    // Ordering is auto-scored by the backend (ticket #212), so the mod's
    // scorer has no manual correct/incorrect buttons — the Score button is
    // all that's needed.
    const scoreButton = modPage.locator('.game-control-card').getByRole('button', { name: 'Score', exact: true });
    await expect(scoreButton).toBeEnabled({ timeout: 30000 });
    await scoreButton.click();

    // Scoring commits atomically; the canonical player's wager (100) landing
    // confirms it finished. correct=false is omitted by the answers API
    // (models.Answer), so correctness is asserted via the awarded points:
    // canonical and reversed orders score their wager, a wrong order scores 0.
    const latestPoints = async (playerId: string) => {
      const answers = await playerAnswers(request, sessionId, modId, modToken, playerId, 0, 0);
      const latest = answers[answers.length - 1];
      return latest ? (latest.points_awarded ?? 0) : undefined;
    };
    await expect.poll(() => latestPoints(p1.playerId)).toBe(100); // canonical order correct
    await expect.poll(() => latestPoints(p2.playerId)).toBe(100); // reversed order correct

    // Wrong order: the scoreboard stays at 0 for that team (the end-to-end
    // check, mirroring the freeform incorrect-answer test).
    await expect(
      modPage.locator('.scoreboard .ant-card').filter({ hasText: `Team C ${prefix}` }),
    ).toContainText('0', { timeout: 30000 });

    await p1.context.close();
    await p2.context.close();
    await p3.context.close();
    await modContext.close();
    await cleanup(request, seeded, { sessionId, modId, modToken, playerIds: [p1.playerId, p2.playerId, p3.playerId] });
  });

  test('ordering: mod sees a shuffled list pre-score, canonical post-score, and numbered scorer answers', async ({
    browser,
    request,
  }) => {
    test.setTimeout(90000);
    const prefix = unique();
    const seeded = await seedStartableOrderingGame(request, prefix);
    const { sessionId, modId, modToken } = await createSession(request, `e2e-session-${prefix}`, seeded.gameId);

    const { context: modContext, page: modPage } = await openModLobby(browser, sessionId, modId, modToken);
    const { context: playerContext, page: playerPage, playerId } = await joinPlayer(
      browser,
      sessionId,
      `Team ${prefix}`,
      `Player ${prefix}`,
    );
    await modPage.locator('.start-button').click();
    await expect(modPage.locator('.active-game')).toBeVisible({ timeout: 30000 });
    await expect(playerPage.locator('.active-game')).toBeVisible({ timeout: 30000 });

    const modBox = modPage.locator('.active-question-box');

    // Pre-score (ticket #215): the mod's question box lists the ordering items
    // in a shuffled order — the server serves the mod the canonical order, so
    // the client shows a deterministic shuffle, always a permutation.
    const modItems = modBox.locator('ul li');
    await expect(modItems).toHaveCount(3, { timeout: 30000 });
    const preScore = (await modItems.allTextContents()).map((t) => t.trim());
    expect(new Set(preScore)).toEqual(new Set(['First', 'Second', 'Third']));

    // The player submits the canonical order (ticket #311: the ordering
    // wager is a free-bet number input, not the round's radio list).
    const card = playerPage.locator('.answer-card');
    await reorderGridTo(card, ['First', 'Second', 'Third']);
    await card.locator('input[placeholder="Any amount"]').fill('100');
    const answerButton = card.getByRole('button', { name: 'Answer', exact: true });
    await expect(answerButton).toBeEnabled();
    await answerButton.click();
    await expect
      .poll(async () => (await playerAnswers(request, sessionId, modId, modToken, playerId, 0, 0)).length)
      .toBe(1);

    // The mod's scorer renders the submitted JSON array as a numbered list,
    // not raw JSON (ticket #215).
    const scorerList = modPage.locator('.answered-or-not ol');
    await expect(scorerList).toHaveCount(1, { timeout: 30000 });
    await expect
      .poll(async () => (await scorerList.locator('li').allTextContents()).map((t) => t.trim()), { timeout: 30000 })
      .toEqual(['First', 'Second', 'Third']);

    // Score, then the mod's question box reveals the canonical order.
    const scoreButton = modPage.locator('.game-control-card').getByRole('button', { name: 'Score', exact: true });
    await expect(scoreButton).toBeEnabled({ timeout: 30000 });
    await scoreButton.click();
    await expect.poll(async () => {
      const answers = await playerAnswers(request, sessionId, modId, modToken, playerId, 0, 0);
      return answers[answers.length - 1]?.correct;
    }).toBe(true);

    await expect
      .poll(async () => (await modBox.locator('ul li').allTextContents()).map((t) => t.trim()), { timeout: 30000 })
      .toEqual(['First', 'Second', 'Third']);

    await playerContext.close();
    await modContext.close();
    await cleanup(request, seeded, { sessionId, modId, modToken, playerIds: [playerId] });
  });

  test('numeric: a player submits a number, the mod sees the off-by amount and scores manually', async ({ browser, request }) => {
    test.setTimeout(90000);
    const prefix = unique();
    const seeded = await seedStartableNumericGame(request, prefix);
    const { sessionId, modId, modToken } = await createSession(request, `e2e-session-${prefix}`, seeded.gameId);

    const { context: modContext, page: modPage } = await openModLobby(browser, sessionId, modId, modToken);
    const { context: playerContext, page: playerPage, playerId } = await joinPlayer(
      browser,
      sessionId,
      `Team ${prefix}`,
      `Player ${prefix}`,
    );
    await modPage.locator('.start-button').click();
    await expect(modPage.locator('.active-game')).toBeVisible({ timeout: 30000 });
    await expect(playerPage.locator('.active-game')).toBeVisible({ timeout: 30000 });

    // The player's answer card shows an InputNumber (not a free-text box).
    const card = playerPage.locator('.answer-card');
    const numericInput = card.locator('.ant-input-number input');
    await expect(numericInput).toBeVisible({ timeout: 30000 });

    // Enter an off-by-one answer, pick a wager and submit.
    await numericInput.fill('101');
    await card.locator('.ant-radio-button-wrapper').filter({ hasText: '100' }).click();
    const answerButton = card.getByRole('button', { name: 'Answer', exact: true });
    await expect(answerButton).toBeEnabled();
    await answerButton.click();

    // The stored answer is the plain number string (the correct answer is 100).
    await expect
      .poll(async () => (await playerAnswers(request, sessionId, modId, modToken, playerId, 0, 0)).length)
      .toBe(1);
    const stored = (await playerAnswers(request, sessionId, modId, modToken, playerId, 0, 0))[0].answer;
    expect(stored).toBe('101');

    // The mod's scorer shows the off-by amount for the numeric answer.
    const scorerTag = modPage.locator('.player-scorer .ant-card .ant-tag');
    await expect(scorerTag).toHaveText('off by 1', { timeout: 30000 });

    // Numeric is scored manually (like freeform): the mod sees the
    // correct/incorrect buttons, and the Score button enables once judged.
    const teamCard = modPage.locator('.player-scorer .ant-card').filter({ hasText: `Team ${prefix}` });
    const correctButton = teamCard.locator('.answer-scorer button').nth(1);
    await expect(correctButton).toBeVisible({ timeout: 30000 });
    await correctButton.click();
    const scoreButton = modPage.locator('.game-control-card').getByRole('button', { name: 'Score', exact: true });
    await expect(scoreButton).toBeEnabled({ timeout: 30000 });
    await scoreButton.click();

    // The mod's manual judgment is honored: the player scores the wager.
    await expect.poll(async () => {
      const answers = await playerAnswers(request, sessionId, modId, modToken, playerId, 0, 0);
      return answers[answers.length - 1]?.correct;
    }).toBe(true);

    // The off-by amount still shows on the post-scoring answers view.
    await expect(scorerTag).toHaveText('off by 1', { timeout: 30000 });

    await playerContext.close();
    await modContext.close();
    await cleanup(request, seeded, { sessionId, modId, modToken, playerIds: [playerId] });
  });
});

// --- Ticket #291: add / remove a player after the game has started --------

// Join a player after the game has already started (ticket #291). Unlike the
// pre-start joinPlayer, the invite link lands in the active game where a
// late-join card (a LobbyPlayer) is shown, and after joining the reload routes
// straight to the gameplay view — there is no "Update" button to wait for, so
// we wait for the answer card instead.
async function joinPlayerMidGame(
  browser: { newContext: (o?: object) => Promise<BrowserContext> },
  sessionId: string,
  teamName: string,
  realName: string,
) {
  const context = await browser.newContext({ baseURL: BASE_URL });
  const page = await context.newPage();
  await page.goto(`/?session_id=${sessionId}`);

  const teamInput = page.locator('input[placeholder="e.g. TriviaLover69"]');
  const realInput = page.locator('input[placeholder="e.g. Jim Bibby"]');
  await expect(teamInput).toBeVisible({ timeout: 30000 });
  await teamInput.fill(teamName);
  await realInput.fill(realName);

  // Pick an icon via the SelectIcon dropdown.
  await page.locator('.ant-select').click();
  await page.locator('.ant-select-dropdown:visible .ant-select-item-option').first().click();

  const joinButton = page.getByRole('button', { name: 'Join game', exact: true });
  await expect(joinButton).toBeEnabled();
  await joinButton.click();

  // The join reloads and the player becomes a member, so the answer card
  // (AnswerQuestion) appears once the current question has loaded.
  await expect(page.locator('.answer-card')).toBeVisible({ timeout: 30000 });
  const playerId = await page.evaluate(() => sessionStorage.getItem('player_id'));
  expect(playerId).toBeTruthy();

  return { context, page, playerId };
}

test.describe('gameplay: add & remove a player after the game has started', () => {
  test('a brand-new player can join an already-started game and answer the current question', async ({
    browser,
    request,
  }) => {
    test.setTimeout(120000);
    const prefix = unique();
    const g = await setupActiveGame(browser, request, prefix);

    // Advance to the second question so the new player is joining mid-game.
    await g.modPage.getByRole('button', { name: 'Next Question', exact: true }).click();
    await expect(g.modPage.locator('.active-question-box')).toContainText(`Second question ${prefix}`, {
      timeout: 30000,
    });
    await expect(g.playerPage.locator('.active-question-box')).toContainText(`Second question ${prefix}`, {
      timeout: 30000,
    });

    const lateTeam = `Late Team ${prefix}`;
    const { context: lateContext, page: latePage, playerId: lateId } = await joinPlayerMidGame(
      browser,
      g.sessionId,
      lateTeam,
      `Late Player ${prefix}`,
    );

    // The late joiner appears in the mod's mid-game roster.
    await expect(g.modPage.locator('.game-lobby .ant-card').filter({ hasText: lateTeam })).toBeVisible({
      timeout: 30000,
    });

    // The late joiner answers the current (second) question.
    await answerQuestion(latePage, 200, 'Late answer');
    await expect
      .poll(async () => (await playerAnswers(request, g.sessionId, g.modId, g.modToken, lateId, 0, 1)).length)
      .toBe(1);

    await lateContext.close();
    await g.playerContext.close();
    await g.modContext.close();
    await cleanup(request, g.seeded, {
      sessionId: g.sessionId,
      modId: g.modId,
      modToken: g.modToken,
      playerIds: [g.playerId, lateId],
    });
  });

  test('the mod can boot (inactivate) a player mid-game and they are greyed out', async ({
    browser,
    request,
  }) => {
    test.setTimeout(120000);
    const prefix = unique();
    const g = await setupActiveGame(browser, request, prefix);

    // The mod boots the joined player via the mid-game roster's per-player
    // action (InactivatePlayer -> DeleteConfirm -> POST /inactivate).
    const roster = g.modPage.locator('.game-lobby');
    const playerCard = roster.locator('.ant-card').filter({ hasText: g.teamName });
    await expect(playerCard).toBeVisible({ timeout: 30000 });
    await playerCard.locator('.anticon-delete').click();
    await g.modPage.locator('.ant-popover:visible').getByRole('button', { name: 'Delete', exact: true }).click();

    // The inactivate is persisted server-side. Player.Active is
    // `json:"active,omitempty"`, so an inactive player's active is omitted
    // (undefined) rather than false — assert the player is not active.
    await expect
      .poll(async () => {
        const data = await request.get(`/gameplay/session/${g.sessionId}/players`, {
          headers: { 'borttrivia-player-token': g.modToken },
        });
        const players = (await data.json()).players ?? [];
        const target = players.find((p: any) => p.id === g.playerId);
        return target ? target.active !== true : false;
      })
      .toBe(true);

    // The roster card greys out once the state bump refetches the roster.
    await expect(playerCard).toHaveCSS('opacity', '0.5', { timeout: 30000 });

    // The booted player's own answer card flips to "You left the game".
    await expect(g.playerPage.getByText('You left the game', { exact: true })).toBeVisible({ timeout: 30000 });

    // Ticket #309: the exited player keeps their greyed-out roster card (and
    // scoreboard row), but takes no space in the mod's scorer bar or the
    // players' status strip.
    await expect(
      g.modPage.locator('.scoreboard .scoreboard-row.inactive').filter({ hasText: g.teamName }),
    ).toBeVisible({ timeout: 30000 });
    await expect(
      g.modPage.locator('.player-scorer .ant-card').filter({ hasText: g.teamName }),
    ).toHaveCount(0, { timeout: 30000 });
    await expect(
      g.playerPage.locator('.player-status-bar').getByText(g.teamName),
    ).toHaveCount(0, { timeout: 30000 });

    await g.playerContext.close();
    await g.modContext.close();
    await cleanup(request, g.seeded, {
      sessionId: g.sessionId,
      modId: g.modId,
      modToken: g.modToken,
      playerIds: [g.playerId],
    });
  });
});

// --- Ticket #295: risky-wager (finale) questions --------------------------

test.describe('gameplay risky-wager (finale) questions', () => {
  test('a player bets 0..max via a slider and scores +wager when correct', async ({
    browser,
    request,
  }) => {
    test.setTimeout(90000);
    const prefix = unique();
    const seeded = await seedStartableRiskyGame(request, prefix);
    const { sessionId, modId, modToken } = await createSession(request, `e2e-session-${prefix}`, seeded.gameId);

    const { context: modContext, page: modPage } = await openModLobby(browser, sessionId, modId, modToken, DEV_USER);
    const { context: playerContext, page: playerPage, playerId } = await joinPlayer(
      browser,
      sessionId,
      `Team ${prefix}`,
      `Player ${prefix}`,
    );

    await modPage.locator('.start-button').click();
    await expect(modPage.locator('.active-game')).toBeVisible({ timeout: 30000 });
    await expect(playerPage.locator('.active-game')).toBeVisible({ timeout: 30000 });

    const card = playerAnswerCard(playerPage);

    // A risky-wager question shows the 0..max slider (no fixed-wager radio
    // buttons), defaulting to the full max (10).
    await expect(card.locator('.ant-slider')).toBeVisible({ timeout: 30000 });
    await expect(card.locator('.ant-radio-button-wrapper')).toHaveCount(0);

    // Bet a half-point amount (7.5) and answer.
    const slider = card.locator('.ant-slider');
    const sliderWidth = (await slider.boundingBox())!.width;
    // 7.5 / 10 -> 75% of the way across.
    await slider.click({ position: { x: sliderWidth * 0.75, y: 8 } });
    await card.locator('textarea[placeholder="Your answer"]').fill('Risky answer');
    const answerButton = card.getByRole('button', { name: 'Answer', exact: true });
    await expect(answerButton).toBeEnabled();
    await answerButton.click();

    // The wager is recorded (0.5-step fractional bets are legal).
    await expect
      .poll(async () => (await playerAnswers(request, sessionId, modId, modToken, playerId, 0, 0)).length)
      .toBe(1);
    const recorded = await playerAnswers(request, sessionId, modId, modToken, playerId, 0, 0);
    expect(recorded[0].wager).toBe(7.5);

    // Mod marks it correct and scores: the player gains their wager (+7.5).
    await scoreCurrentQuestion(modPage, true);
    await expect(
      modPage.locator('.scoreboard .ant-card').filter({ hasText: `Team ${prefix}` }),
    ).toContainText('7.5', { timeout: 30000 });

    await playerContext.close();
    await modContext.close();
    await cleanup(request, seeded, { sessionId, modId, modToken, playerIds: [playerId] });
  });

  test('a wrong risky-wager answer deducts the wager (negative points)', async ({
    browser,
    request,
  }) => {
    test.setTimeout(90000);
    const prefix = unique();
    const seeded = await seedStartableRiskyGame(request, prefix);
    const { sessionId, modId, modToken } = await createSession(request, `e2e-session-${prefix}`, seeded.gameId);

    const { context: modContext, page: modPage } = await openModLobby(browser, sessionId, modId, modToken, DEV_USER);
    const { context: playerContext, page: playerPage, playerId } = await joinPlayer(
      browser,
      sessionId,
      `Team ${prefix}`,
      `Player ${prefix}`,
    );

    await modPage.locator('.start-button').click();
    await expect(playerPage.locator('.active-game')).toBeVisible({ timeout: 30000 });

    const card = playerAnswerCard(playerPage);
    await expect(card.locator('.ant-slider')).toBeVisible({ timeout: 30000 });

    // Bet 5 (halfway across the 0..10 slider) and answer wrong.
    const slider = card.locator('.ant-slider');
    const sliderWidth = (await slider.boundingBox())!.width;
    await slider.click({ position: { x: sliderWidth * 0.5, y: 8 } });
    await card.locator('textarea[placeholder="Your answer"]').fill('Wrong risky answer');
    const answerButton = card.getByRole('button', { name: 'Answer', exact: true });
    await expect(answerButton).toBeEnabled();
    await answerButton.click();

    await expect
      .poll(async () => (await playerAnswers(request, sessionId, modId, modToken, playerId, 0, 0)).length)
      .toBe(1);

    // Mod marks it incorrect and scores: the player loses their wager (−5).
    await scoreCurrentQuestion(modPage, false);
    await expect(
      modPage.locator('.scoreboard .ant-card').filter({ hasText: `Team ${prefix}` }),
    ).toContainText('-5', { timeout: 30000 });

    // The player's status card shows the negative points awarded.
    await expect(playerPage.locator('.player-status-bar .anticon-close-square')).toBeVisible({
      timeout: 30000,
    });

    await playerContext.close();
    await modContext.close();
    await cleanup(request, seeded, { sessionId, modId, modToken, playerIds: [playerId] });
  });
});
