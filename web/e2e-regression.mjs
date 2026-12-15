// Automated Chromium mobile/offline fault-injection regression suite for Clee.
// Usage: CLEE_E2E_URL=http://127.0.0.1:18769 PLAYWRIGHT_CORE=/path/to/playwright-core npm run test:e2e
import { createRequire } from "node:module";

const require = createRequire(import.meta.url);
const pwPath = process.env.PLAYWRIGHT_CORE || "playwright-core";
const { chromium } = require(pwPath);
const base = process.env.CLEE_E2E_URL || "http://127.0.0.1:8765";

async function idbCounts(page) {
  return page.evaluate(async () => {
    const db = await new Promise((res, rej) => {
      const q = indexedDB.open("clee_local_v1", 1);
      q.onsuccess = () => res(q.result);
      q.onerror = () => rej(q.error);
    });
    return Promise.all(
      ["pending_ops", "notes"].map(
        (s) =>
          new Promise((res) => {
            const q = db.transaction(s).objectStore(s).count();
            q.onsuccess = () => res(q.result);
          })
      )
    );
  });
}

async function run() {
  const executablePath = process.env.CHROMIUM_PATH || process.env.DOCUMD_CHROME || undefined;
  const browser = await chromium.launch({ headless: true, executablePath });
  try {
    // 1. Offline QuotaExceededError -> input MUST stay intact, error shown
    {
      const ctx = await browser.newContext({ viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true });
      const page = await ctx.newPage();
      await page.goto(base, { waitUntil: "networkidle" });
      await ctx.setOffline(true);
      await page.evaluate(() => {
        IDBObjectStore.prototype.put = function () {
          throw new DOMException("injected quota failure", "QuotaExceededError");
        };
      });
      await page.getByTestId("capture-input").fill("配额失败不可丢失");
      await page.getByTestId("capture-submit").click();
      await page.waitForSelector('[data-testid="toast"]');
      const val = await page.getByTestId("capture-input").inputValue();
      const toast = await page.getByTestId("toast").textContent();
      if (val !== "配额失败不可丢失" || !toast.includes("保存失败")) {
        throw new Error(`Quota test failed: val=${val} toast=${toast}`);
      }
      console.log("E2E_1_QUOTA_PRESERVES_INPUT_OK");
      await ctx.close();
    }

    // 2. Typing while slow save request is in flight:
    //    - Pure whitespace "\n    " MUST NOT be wiped
    //    - Submitting "\n    code" MUST preserve 4-space Markdown indentation in server DB
    {
      const ctx = await browser.newContext({ viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true });
      const page = await ctx.newPage();
      await page.goto(base, { waitUntil: "networkidle" });
      let delayOnce = true;
      await page.route("**/api/notes", async (route) => {
        if (route.request().method() !== "POST") return route.continue();
        if (delayOnce) {
          delayOnce = false;
          await new Promise((r) => setTimeout(r, 450));
        }
        return route.continue();
      });
      await page.getByTestId("capture-input").fill("delayed");
      await page.getByTestId("capture-submit").click();
      await page.waitForTimeout(100);
      await page.getByTestId("capture-input").fill("delayed\n    ");
      await page.waitForFunction(() => !document.querySelector('[data-testid="capture-submit"]').textContent.includes("保存中"));
      const afterWhitespace = await page.getByTestId("capture-input").inputValue();
      if (afterWhitespace !== "\n    ") {
        throw new Error(`P2-1 pure whitespace suffix wiped: input=${JSON.stringify(afterWhitespace)}`);
      }
      // Continue typing "code" and submit -> server MUST store "    code" (4 spaces preserved!)
      await page.getByTestId("capture-input").fill("\n    code");
      const [secondResp] = await Promise.all([
        page.waitForResponse((r) => r.url().endsWith("/api/notes") && r.request().method() === "POST"),
        page.getByTestId("capture-submit").click(),
      ]);
      const savedJSON = await secondResp.json();
      if (!savedJSON.note || savedJSON.note.md !== "    code") {
        throw new Error(`P2-1 leading 4-space indentation stripped on submit: got ${JSON.stringify(savedJSON.note?.md)}`);
      }
      console.log("E2E_2_SLOW_SAVE_WHITESPACE_AND_INDENT_PRESERVED_OK:", JSON.stringify(savedJSON.note.md));
      await ctx.close();
    }

    // 2b. NoteView detail editor slow PUT concurrent typing MUST stay in edit mode,
    //     preserve suffix, AND second save MUST use base_rev === 2 cleanly
    {
      const ctx = await browser.newContext({ viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true });
      const page = await ctx.newPage();
      await page.goto(base, { waitUntil: "networkidle" });
      await page.locator(".note-row", { hasText: "delayed" }).first().click();
      await page.waitForSelector('[data-testid="edit-note-btn"]');
      await page.getByTestId("edit-note-btn").click();
      await page.waitForSelector('[data-testid="note-editor"]');

      const putBaseRevs = [];
      let delayFirstPut = true;
      await page.route("**/api/notes/*", async (route) => {
        if (route.request().method() !== "PUT") return route.continue();
        putBaseRevs.push(route.request().postDataJSON()?.base_rev);
        if (delayFirstPut) {
          delayFirstPut = false;
          await new Promise((r) => setTimeout(r, 450));
        }
        return route.continue();
      });
      await page.getByTestId("note-editor").fill("editV2");
      await page.getByTestId("save-note-btn").click();
      await page.waitForTimeout(100);
      await page.getByTestId("note-editor").fill("editV2suffix");
      await page.waitForFunction(() => !document.querySelector('[data-testid="save-note-btn"]')?.textContent.includes("保存中"));
      const liveVal = await page.getByTestId("note-editor").inputValue();
      if (liveVal !== "editV2suffix") {
        throw new Error(`NoteView slow-save lost suffix: got ${JSON.stringify(liveVal)}`);
      }
      // Second save MUST advance cleanly with base_rev === 2!
      const [secondPutResp] = await Promise.all([
        page.waitForResponse((r) => r.request().method() === "PUT" && r.url().includes("/api/notes/")),
        page.getByTestId("save-note-btn").click(),
      ]);
      const secondPutJSON = await secondPutResp.json();
      if (putBaseRevs[0] !== 1 || putBaseRevs[1] !== 2 || secondPutJSON.note?.rev !== 3 || secondPutJSON.note?.md !== "editV2suffix") {
        throw new Error(`NoteView sequential slow-PUT failed: baseRevs=${JSON.stringify(putBaseRevs)} resp=${JSON.stringify(secondPutJSON)}`);
      }
      console.log("E2E_2B_NOTEVIEW_SLOW_SAVE_AND_BASE_REV_2_OK:", putBaseRevs);
      await ctx.close();
    }

    // 2b-conflict. Slow PUT returning 409 conflict MUST stay in editor & preserve newly typed text
    {
      const ctx = await browser.newContext({ viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true });
      const page = await ctx.newPage();
      await page.goto(base, { waitUntil: "networkidle" });
      // Create a fresh note via API
      const createRes = await fetch(`${base}/api/notes`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ md: "# 冲突慢保存基线\n\ninitial-rev1" }),
      });
      const created = await createRes.json();
      const noteID = created.note.id;

      await page.goto(`${base}/n/${encodeURIComponent(noteID)}`, { waitUntil: "networkidle" });
      await page.waitForSelector('[data-testid="edit-note-btn"]');
      await page.getByTestId("edit-note-btn").click();
      await page.waitForSelector('[data-testid="note-editor"]');

      // Another writer advances server note to rev 2 while our editor still has rev 1
      const otherRes = await fetch(`${base}/api/notes/${encodeURIComponent(noteID)}`, {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ base_rev: 1, md: "other-update" }),
      });
      if (otherRes.status !== 200) throw new Error(`Failed to inject concurrent rev 2: ${otherRes.status}`);

      let delayConflictPut = true;
      let saw409 = false;
      page.on("response", (r) => {
        if (r.request().method() === "PUT" && r.url().includes(`/api/notes/${noteID}`) && r.status() === 409) {
          saw409 = true;
        }
      });
      await page.route(`**/api/notes/${noteID}`, async (route) => {
        if (route.request().method() !== "PUT") return route.continue();
        if (delayConflictPut) {
          delayConflictPut = false;
          await new Promise((r) => setTimeout(r, 450));
        }
        return route.continue();
      });

      await page.getByTestId("note-editor").fill("submitted-conflict");
      await page.getByTestId("save-note-btn").click();
      await page.waitForTimeout(100);
      await page.getByTestId("note-editor").fill("submitted-conflict\nUNSAVED-LATEST-conflict");
      await page.waitForSelector('[data-testid="conflict-preserve-banner"]');
      if (!saw409) throw new Error("Expected 409 response on slow conflicting PUT");
      if (new URL(page.url()).pathname === "/proposals") {
        throw new Error("P0-2 REGRESSION: navigated away to /proposals and discarded newer edits!");
      }
      const preserved = await page.getByTestId("note-editor").inputValue();
      if (preserved !== "submitted-conflict\nUNSAVED-LATEST-conflict") {
        throw new Error(`P0-2 REGRESSION: newer text lost on 409! got=${JSON.stringify(preserved)}`);
      }
      // Also verify slow "另存为新笔记" (conflict-save-new-btn) concurrent typing protection:
      let delaySaveAsNew = true;
      await page.route("**/api/notes", async (route) => {
        if (route.request().method() !== "POST") return route.continue();
        if (delaySaveAsNew) {
          delaySaveAsNew = false;
          await new Promise((r) => setTimeout(r, 450));
        }
        return route.continue();
      });
      await page.getByTestId("conflict-save-new-btn").click();
      await page.waitForTimeout(100);
      await page.getByTestId("note-editor").fill("submitted-conflict\nUNSAVED-LATEST-conflict\ntyped-during-save-as");
      await page.waitForFunction(() => !document.querySelector('[data-testid="conflict-save-new-btn"]')?.disabled);
      if (new URL(page.url()).pathname !== `/n/${noteID}`) {
        throw new Error(`REGRESSION: slow conflict-save-new navigated away to ${page.url()}!`);
      }
      const afterSlowSaveAs = await page.getByTestId("note-editor").inputValue();
      if (!afterSlowSaveAs.includes("typed-during-save-as")) {
        throw new Error(`REGRESSION: typed-during-save-as lost! got=${JSON.stringify(afterSlowSaveAs)}`);
      }
      // Re-save full text -> now submittedMD === draft(), so full latest text enters Proposals Inbox
      await page.getByTestId("conflict-resave-btn").click();
      await page.waitForFunction(() => window.location.pathname === "/proposals");
      const propsJSON = await (await fetch(`${base}/api/proposals?status=pending`)).json();
      const hasLatestInProposal = propsJSON.proposals.some((p) =>
        p.items.some((it) => it.note_id === noteID && it.after_md?.includes("typed-during-save-as"))
      );
      if (!hasLatestInProposal) {
        throw new Error("Expected latest text (including typed-during-save-as) persisted in proposal after second save");
      }
      console.log("E2E_2B_CONFLICT_SLOW_PUT_AND_SAVE_AS_NEW_PRESERVES_TEXT_OK");
      await ctx.close();
    }

    // 2c. 409 conflict with DIFFERENT body under same note_id MUST:
    //     - actually observe HTTP 409
    //     - show pending badge on list row & show local draft preview in detail banner
    //     - NEVER wipe local draft when editing & saving the server note
    //     - NEVER wipe unsaved server edits in editor when clicking "另存为新笔记" or "丢弃本地草稿"
    {
      const ctx = await browser.newContext({ viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true });
      const page = await ctx.newPage();
      await page.goto(base, { waitUntil: "networkidle" });
      await ctx.setOffline(true);
      await page.getByTestId("capture-input").fill("local-different");
      await page.getByTestId("capture-submit").click();
      await page.waitForTimeout(300);
      const op = await page.evaluate(() => new Promise((res) => {
        const q = indexedDB.open("clee_local_v1", 1);
        q.onsuccess = () => {
          const r = q.result.transaction("pending_ops").objectStore("pending_ops").getAll();
          r.onsuccess = () => res(r.result[0]);
        };
      }));
      // Inject a conflicting different note on the server under the SAME note_id & assert HTTP 201
      const injResp = await fetch(`${base}/api/notes`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ note_id: op.note_id, md: "server-different" }),
      });
      if (injResp.status !== 201) {
        throw new Error(`Conflict injection failed: status=${injResp.status}`);
      }
      let saw409Post = false;
      page.on("response", (r) => {
        if (r.request().method() === "POST" && r.url().endsWith("/api/notes") && r.status() === 409) {
          saw409Post = true;
        }
      });
      await ctx.setOffline(false);
      await page.waitForFunction(() => navigator.onLine);
      await page.waitForTimeout(900);
      if (!saw409Post) {
        throw new Error("Expected real HTTP 409 on POST /api/notes during offline queue flush");
      }
      // List row MUST still show 待同步 badge
      const rowText = await page.getByTestId(`note-row-${op.note_id}`).textContent();
      if (!rowText || !rowText.includes("待同步")) {
        throw new Error(`Expected 待同步 badge on conflicting list row, got: ${JSON.stringify(rowText)}`);
      }
      // Open detail -> MUST display local draft in preview banner!
      await page.getByTestId(`note-row-${op.note_id}`).click();
      await page.waitForSelector('[data-testid="pending-draft-preview"]');
      const previewText = await page.getByTestId("pending-draft-preview").textContent();
      if (!previewText?.includes("local-different")) {
        throw new Error(`Expected local-different visible in conflict banner, got: ${JSON.stringify(previewText)}`);
      }
      // First: edit & SAVE server note (PUT 200) -> MUST NOT wipe conflicting local-different from pending_ops!
      await page.getByTestId("edit-note-btn").click();
      await page.getByTestId("note-editor").fill("server-different-edited");
      await page.getByTestId("save-note-btn").click();
      await page.waitForSelector('[data-testid="note-prose"]');
      await page.waitForSelector('[data-testid="pending-draft-preview"]');
      const stillPendingAfterPut = await page.evaluate(() => new Promise((res) => {
        const q = indexedDB.open("clee_local_v1", 1);
        q.onsuccess = () => {
          const r = q.result.transaction("pending_ops").objectStore("pending_ops").getAll();
          r.onsuccess = () => res(r.result);
        };
      }));
      if (!stillPendingAfterPut.some((x) => x.md === "local-different")) {
        throw new Error(`REGRESSION: saving server note wiped local-different! pending=${JSON.stringify(stillPendingAfterPut)}`);
      }
      // Second: edit server note WITHOUT saving yet, then click "另存为新笔记" on pending banner ->
      // MUST save local-different as a new note WITHOUT leaving editor or wiping unsaved server edits!
      await page.getByTestId("edit-note-btn").click();
      await page.getByTestId("note-editor").fill("server-unsaved-pending-new");
      await page.getByTestId("save-pending-as-new-btn").click();
      await page.waitForFunction(() => !document.querySelector('[data-testid="pending-op-banner"]'));
      const stillInEditor = await page.getByTestId("note-editor").inputValue();
      if (stillInEditor !== "server-unsaved-pending-new") {
        throw new Error(`REGRESSION: save-pending-as-new wiped unsaved server edit! got=${JSON.stringify(stillInEditor)}`);
      }
      // Now save the edited server note & verify BOTH server note and newly rescued local-different exist!
      await page.getByTestId("save-note-btn").click();
      await page.waitForSelector('[data-testid="note-prose"]');
      const [remAfterSaveNew] = await idbCounts(page);
      const allNotesAfter = (await (await fetch(`${base}/api/notes?limit=50`)).json()).notes;
      const serverNoteAfter = (await (await fetch(`${base}/api/notes/${encodeURIComponent(op.note_id)}`)).json()).note;
      if (remAfterSaveNew !== 0 || serverNoteAfter.md !== "server-unsaved-pending-new" || !allNotesAfter.some((n) => n.title.includes("local-different"))) {
        throw new Error(`Conflict rescue failed: rem=${remAfterSaveNew} server=${serverNoteAfter.md} notes=${JSON.stringify(allNotesAfter.map((n) => n.title))}`);
      }
      console.log("E2E_2C_409_CONFLICT_RESCUE_PRESERVES_UNSAVED_SERVER_EDIT_OK");

      // Also verify clicking "丢弃本地草稿" while editing unsaved server text MUST keep editor draft!
      await ctx.setOffline(true);
      await page.goto(base, { waitUntil: "networkidle" }).catch(() => {});
      await page.getByTestId("capture-input").fill("local-to-discard");
      await page.getByTestId("capture-submit").click();
      await page.waitForTimeout(250);
      const op2 = await page.evaluate(() => new Promise((res) => {
        const q = indexedDB.open("clee_local_v1", 1);
        q.onsuccess = () => {
          const r = q.result.transaction("pending_ops").objectStore("pending_ops").getAll();
          r.onsuccess = () => res(r.result[0]);
        };
      }));
      await fetch(`${base}/api/notes`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ note_id: op2.note_id, md: "server-for-discard" }),
      });
      await ctx.setOffline(false);
      await page.waitForFunction(() => navigator.onLine);
      await page.waitForTimeout(800);
      await page.goto(`${base}/n/${encodeURIComponent(op2.note_id)}`, { waitUntil: "networkidle" });
      await page.waitForSelector('[data-testid="pending-draft-preview"]');
      await page.getByTestId("edit-note-btn").click();
      await page.getByTestId("note-editor").fill("server-unsaved-discard");
      page.once("dialog", (d) => d.accept());
      await page.getByTestId("discard-pending-btn").click();
      await page.waitForFunction(() => !document.querySelector('[data-testid="pending-op-banner"]'));
      const afterDiscardEditor = await page.getByTestId("note-editor").inputValue();
      if (afterDiscardEditor !== "server-unsaved-discard") {
        throw new Error(`REGRESSION: discard-pending overwrote unsaved server edit! got=${JSON.stringify(afterDiscardEditor)}`);
      }
      console.log("E2E_2D_DISCARD_PENDING_PRESERVES_UNSAVED_SERVER_EDIT_OK");
      await ctx.close();
    }

    // 3. Dropped ACK + offline 2nd note + offline cold reload + persistent 500 does NOT block 2nd item + dead-letter open & discard
    {
      const ctx = await browser.newContext({ viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true });
      const page = await ctx.newPage();
      await page.goto(base, { waitUntil: "networkidle" });
      await page.evaluate(() => navigator.serviceWorker.ready);

      // First capture: server commits 201, phone enters tunnel before ACK
      let dropFirst = true;
      await page.route("**/api/notes", async (route) => {
        if (route.request().method() !== "POST") return route.continue();
        const body = route.request().postDataJSON();
        if (dropFirst) {
          dropFirst = false;
          await route.fetch();
          await ctx.setOffline(true);
          return route.abort("failed");
        }
        // Simulate one permanently broken 500 item + one 422 item to verify non-blocking flush & dead-letter UI
        if (body.md && body.md.includes("SIMULATE_500")) {
          return route.fulfill({ status: 500, contentType: "application/json", body: JSON.stringify({ error: "server exploded" }) });
        }
        if (body.md && body.md.includes("SIMULATE_422")) {
          return route.fulfill({ status: 422, contentType: "application/json", body: JSON.stringify({ error: "invalid payload" }) });
        }
        return route.continue();
      });

      await page.getByTestId("capture-input").fill("# 丢回执测试\n\n首条内容。");
      await page.getByTestId("capture-submit").click();
      await page.waitForFunction(() => !navigator.onLine);
      await page.waitForTimeout(250);

      // Capture 3 more notes while offline: SIMULATE_500, SIMULATE_422, and normal OK note AFTER them
      for (const text of [
        "# 失败500项\n\nSIMULATE_500",
        "# 失败422项\n\nSIMULATE_422",
        "# 队列尾部正常笔记\n\n不能被前面 500/422 阻塞。",
      ]) {
        await page.getByTestId("capture-input").fill(text);
        await page.getByTestId("capture-submit").click();
        await page.waitForTimeout(180);
      }

      // Cold reload offline -> SW precache serves app shell without black screen
      await page.reload({ waitUntil: "domcontentloaded" });
      await page.waitForSelector('[data-testid="pending-sync-pill"]');
      console.log("E2E_3_OFFLINE_COLD_RELOAD_OK");

      // Reconnect -> 丢回执测试 (200 idempotent) + 队列尾部正常笔记 (201) MUST BOTH flush despite 500 & 422 ahead of it!
      await ctx.setOffline(false);
      await page.waitForFunction(() => navigator.onLine);
      await page.waitForTimeout(900);

      const [remPending] = await idbCounts(page);
      if (remPending !== 2) {
        throw new Error(`Expected 2 failed ops remaining (500 + 422) while normal tail flushed, got ${remPending}`);
      }
      const serverNotes = (await (await fetch(base + "/api/notes")).json()).notes.map((n) => n.title);
      if (!serverNotes.includes("队列尾部正常笔记") || !serverNotes.includes("丢回执测试")) {
        throw new Error(`Tail note blocked by earlier 500/422! serverNotes=${JSON.stringify(serverNotes)}`);
      }
      console.log("E2E_4_500_AND_422_DO_NOT_BLOCK_QUEUE_OK");

      // Click the 422 pending note WHILE ONLINE -> MUST open cleanly (NOT 404!) and show discard button!
      await page.locator(".note-row", { hasText: "失败422项" }).first().click();
      await page.waitForSelector('[data-testid="pending-op-banner"]');
      await page.waitForSelector('[data-testid="discard-pending-btn"]');
      page.once("dialog", (d) => d.accept());
      await page.getByTestId("discard-pending-btn").click();
      await page.waitForTimeout(300);
      const [afterDiscard] = await idbCounts(page);
      if (afterDiscard !== 1) {
        throw new Error(`Expected 1 pending after discarding 422 dead-letter, got ${afterDiscard}`);
      }
      console.log("E2E_5_DEAD_LETTER_OPEN_ONLINE_AND_DISCARD_OK");
      await ctx.close();
    }
  } finally {
    await browser.close();
  }
}

run().catch((err) => {
  console.error(err);
  process.exit(1);
});
