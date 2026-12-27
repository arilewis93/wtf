#!/usr/bin/env node
// Clicks through the Send only controls in a real browser. Run by
// TestPreviewLive, which serves the pages over real storage:
//   node send-only.js <base-url> <phone|desktop> <screenshot-dir>
"use strict";
const assert = require("assert");
const fs = require("fs");
const path = require("path");
const { chromium } = require("playwright");

const [base, viewport, out] = process.argv.slice(2);
const phone = viewport === "phone";
fs.mkdirSync(out, { recursive: true });

(async () => {
  const browser = await chromium.launch();
  const context = await browser.newContext(phone
    ? { viewport: { width: 390, height: 844 }, deviceScaleFactor: 2, hasTouch: true, isMobile: true }
    : { viewport: { width: 1440, height: 900 }, deviceScaleFactor: 2 });
  await context.addCookies([{ name: process.env.WTF_COOKIE_NAME, value: process.env.WTF_COOKIE_VALUE,
    domain: "localhost", path: "/", secure: true, httpOnly: true, sameSite: "Lax" }]);
  const page = await context.newPage();
  page.setDefaultTimeout(8000);
  const errors = [];
  let expectFailure = false;
  page.on("pageerror", (e) => errors.push(String(e)));
  page.on("console", (m) => { if (m.type() === "error" && !expectFailure) errors.push(m.text()); });

  const press = (sel) => (phone ? page.tap(sel) : page.click(sel));
  const state = async (id) => (await fetch(base + "/test/state/" + id)).json();
  const step = async (name) => {
    const wide = await page.evaluate(() => document.documentElement.scrollWidth - window.innerWidth);
    assert(wide <= 0, name + ": the page scrolls sideways by " + wide);
    await page.waitForTimeout(250);
    await page.screenshot({ path: path.join(out, `live-${name}-${viewport}.png`), caret: "initial" }); // hiding the caret would inject a style the page refuses
    console.log("ok", viewport, name);
  };
  const tick = async (id) => {
    const saved = page.waitForResponse((r) => r.request().method() === "POST" && r.url().endsWith(`/ui/devices/${id}/send-only`));
    await press(`.check-box:has(#send-only-box-${id})`);
    await saved;
    await page.waitForTimeout(100);
  };
  const closeDialog = () => press("#link-dialog [data-close-dialog]");

  // Ticked while the QR code is on screen.
  await page.goto(base + "/");
  await press("#row-d_slot .btn:has-text('Finish linking')");
  await page.waitForSelector("#send-only-box-d_slot");
  if (phone) await press("[data-link-mode=qr]");
  await page.waitForFunction(() => { const i = document.querySelector(".qr-code"); return i && i.offsetParent && i.naturalWidth > 0; });
  const box = await page.locator(".check-box").boundingBox();
  assert(box.height >= 44, "the choice is " + box.height + "px high");
  assert.strictEqual((await state("d_slot")).send_only, false);
  await tick("d_slot");
  assert.strictEqual((await state("d_slot")).send_only, true, "ticked but not in force");
  assert(await page.isChecked("#send-only-box-d_slot"));
  assert.strictEqual(await page.locator(".send-only-choice .form-error:visible").count(), 0, "an error that did not happen");
  assert.strictEqual(await page.locator(".send-only-ask").count(), 0, "a code on screen is nothing to delete");
  assert.strictEqual((await page.request.get(base + "/ui/devices/d_slot/qr.png")).status(), 200, "the code went away");
  assert(await page.locator("#row-d_slot .tag:has-text('Send only')").count(), "the row behind was not redrawn");
  assert(await page.locator(".qr-code").isVisible());
  await step("qr-ticked");

  // The pairing code keeps the choice.
  await press("[data-link-mode=pair]");
  await page.fill("#pair-phone-d_slot", "+15555550177");
  await press(".pair-form .btn-primary");
  await page.waitForSelector("#pair-code-value");
  assert(await page.isChecked("#send-only-box-d_slot"));
  await step("pair-code");
  await tick("d_slot");
  assert.strictEqual((await state("d_slot")).send_only, false);
  assert.strictEqual(await page.locator("#row-d_slot .tag").count(), 0);

  // A save that fails puts the box back and says so.
  for (const fail of [(r) => r.fulfill({ status: 500, body: "no" }), (r) => r.abort()]) {
    expectFailure = true;
    await page.route("**/send-only", fail);
    await press(".check-box");
    await page.waitForSelector("[data-save-failed]:visible");
    assert.strictEqual(await page.isChecked("#send-only-box-d_slot"), false, "looks on, and is not");
    assert(await page.isEnabled("#send-only-box-d_slot"));
    await step("save-failed");
    await page.unroute("**/send-only");
    await page.waitForTimeout(100);
    expectFailure = false;
    await tick("d_slot"); // and it can be tried again
    assert.strictEqual((await state("d_slot")).send_only, true);
    assert.strictEqual(await page.locator("[data-save-failed]:visible").count(), 0);
    await tick("d_slot");
  }
  await closeDialog();

  // Something is stored: nothing happens until the person says so.
  await press("#row-d_old .btn:has-text('Finish linking')");
  await page.waitForSelector("#send-only-box-d_old");
  await tick("d_old");
  assert.deepStrictEqual(await state("d_old"), { send_only: false, stored: 1 });
  assert.strictEqual(await page.isChecked("#send-only-box-d_old"), false);
  await step("asks-first");
  const target = await page.locator(".send-only-ask .btn").boundingBox();
  if (phone) assert(target.height >= 44, "the delete button is " + target.height + "px high");
  await press(".send-only-ask .btn");
  await page.waitForSelector("#send-only-box-d_old:checked");
  assert.deepStrictEqual(await state("d_old"), { send_only: true, stored: 0 });
  await closeDialog();

  // A number being linked for the first time has no row yet.
  await press("[data-open-dialog=link-dialog]:has-text('Link WhatsApp')");
  const id = (await page.waitForSelector(".check-box input")).getAttribute("id").then((v) => v.replace("send-only-box-", ""));
  await tick(await id);
  assert.strictEqual((await state(await id)).send_only, true);
  await closeDialog();

  // From a linked number's menu: on, then off.
  await page.goto(base + "/");
  await press("#row-d_work [data-menu-trigger]");
  await step("menu");
  await press("#row-d_work [role=menuitem]:has-text('Turn on send only')");
  await step("turn-on");
  assert.deepStrictEqual(await state("d_work"), { send_only: false, stored: 1 });
  await Promise.all([page.waitForNavigation(), press("#send-only-d_work .btn:has-text('Delete and turn on')")]);
  assert.deepStrictEqual(await state("d_work"), { send_only: true, stored: 0 });
  assert(await page.locator("#row-d_work .tag:has-text('Send only')").isVisible());
  await step("home");
  await press("#row-d_work [data-menu-trigger]");
  await press("#row-d_work [role=menuitem]:has-text('Turn off send only')");
  await Promise.all([page.waitForNavigation(), press("#send-only-d_work .btn:has-text('Turn off')")]);
  assert.strictEqual((await state("d_work")).send_only, false);

  assert.deepStrictEqual(errors, [], "console errors");
  await browser.close();
})().catch((e) => { console.error(e); process.exit(1); });
