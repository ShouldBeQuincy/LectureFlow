// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.
//
// Real-browser geometry guard for settings-trim R13/R14. It is intentionally
// not run by `go test`: it needs Playwright, an installed Chromium/Chrome and
// LectureFlow's mock web server. Start the mock server on port 8433, then run:
//
//   LECTUREFLOW_PLAYWRIGHT_ROOT=<directory-with-playwright> \
//   node --max-old-space-size=512 web/testdata/settings_trim_layout_browser.mjs
//
// Optional environment: LECTUREFLOW_BROWSER_EXE and LECTUREFLOW_SETTINGS_URL.

import assert from 'node:assert/strict';
import path from 'node:path';
import { createRequire } from 'node:module';

const moduleRoot = process.env.LECTUREFLOW_PLAYWRIGHT_ROOT;
if (!moduleRoot) throw new Error('set LECTUREFLOW_PLAYWRIGHT_ROOT to a directory whose package.json can resolve playwright');
const require = createRequire(path.join(path.resolve(moduleRoot), 'package.json'));
const { chromium } = require('playwright');
const executablePath = process.env.LECTUREFLOW_BROWSER_EXE || 'C:/Program Files/Google/Chrome/Application/chrome.exe';
const url = process.env.LECTUREFLOW_SETTINGS_URL || 'http://127.0.0.1:8433/?mock=oai_signed_in#/settings';

const timeout = (promise, ms, label) => Promise.race([
  promise,
  new Promise((_, reject) => setTimeout(() => reject(new Error(`timeout after ${ms} ms: ${label}`)), ms)),
]);

let browser;
try {
  browser = await timeout(chromium.launch({ executablePath, headless: true, args: ['--no-first-run', '--disable-gpu', '--disable-extensions'] }), 30000, 'launch browser');

  // R13: at the two widths where the directory is a sticky top row, the
  // card's live scroll margin follows the directory's actual rendered
  // height. A click then leaves the target title below the sticky row.
  for (const width of [700, 375]) {
    const page = await browser.newPage({ viewport: { width, height: width === 375 ? 812 : 800 } });
    await timeout(page.goto(url, { waitUntil: 'domcontentloaded' }), 30000, `${width}: load settings`);
    await page.locator('#set-providers .set-budget-summary').waitFor();
    await page.waitForTimeout(300);
    const before = await page.evaluate(() => {
      const toc = document.querySelector('.set-toc');
      const card = document.querySelector('#set-holidays');
      return {
        tocHeight: toc.getBoundingClientRect().height,
        margin: parseFloat(getComputedStyle(card).scrollMarginTop),
        variable: parseFloat(getComputedStyle(document.querySelector('.page-settings')).getPropertyValue('--set-toc-offset')),
      };
    });
    assert.ok(before.tocHeight > 0, `${width}: measured the sticky directory`);
    assert.ok(before.margin >= before.tocHeight + 23 && Math.abs(before.margin - before.variable) < 1, `${width}: scroll margin ${before.margin} follows directory height ${before.tocHeight}`);
    await page.locator('[data-fkey="set:toc:holidays"]').click();
    await page.waitForTimeout(350);
    const after = await page.evaluate(() => {
      const toc = document.querySelector('.set-toc').getBoundingClientRect();
      const card = document.querySelector('#set-holidays').getBoundingClientRect();
      return { tocBottom: toc.bottom, cardTop: card.top };
    });
    assert.ok(after.cardTop >= after.tocBottom - 1, `${width}: target card top ${after.cardTop} is not hidden behind directory bottom ${after.tocBottom}`);
    await page.close();
  }

  // R14: at phone width each usage label is above its value, with no
  // overlap, and the longest provider buttons stay inside their card.
  {
    const page = await browser.newPage({ viewport: { width: 375, height: 812 } });
    await timeout(page.goto(url, { waitUntil: 'domcontentloaded' }), 30000, '375: load settings usage');
    await page.locator('#set-providers .pv-sub').first().waitFor();
    await page.locator('.pv-sub-usage-fold').evaluateAll((folds) => folds.forEach((fold) => { fold.open = true; }));
    await page.waitForTimeout(100);
    const layout = await page.evaluate(() => {
      const cells = [...document.querySelectorAll('#set-providers .pv-sub-usage .pu-cell')]
        .filter((cell) => cell.getClientRects().length)
        .map((cell) => {
          const label = cell.querySelector('.pu-k')?.getBoundingClientRect();
          const value = cell.querySelector('.pu-v')?.getBoundingClientRect();
          return label && value ? { labelBottom: label.bottom, valueTop: value.top, labelRight: label.right, valueLeft: value.left } : null;
        })
        .filter(Boolean);
      const buttons = [...document.querySelectorAll('#set-providers .pv-sub .btn')]
        .filter((button) => button.getClientRects().length)
        .map((button) => {
          const b = button.getBoundingClientRect();
          const card = button.closest('.pv-sub').getBoundingClientRect();
          return { left: b.left, right: b.right, cardLeft: card.left, cardRight: card.right };
        });
      return { cells, buttons };
    });
    assert.ok(layout.cells.length > 0, '375: measured subscription usage cells');
    assert.ok(layout.cells.every((cell) => cell.labelBottom <= cell.valueTop + 1), '375: every usage label is above its value');
    assert.ok(layout.buttons.length > 0, '375: measured subscription buttons');
    assert.ok(layout.buttons.every((button) => button.left >= button.cardLeft - 1 && button.right <= button.cardRight + 1), '375: subscription buttons stay inside the card');
    await page.close();
  }

  console.log('settings trim layout browser checks: ok');
} finally {
  if (browser) await browser.close();
}
