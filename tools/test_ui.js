// Checks the web UI in a headless browser against a fake device and API:
// markup in a station name or filter must stay text, and the WiFi password
// is only sent when it changes.
//
//   node tools/test_ui.js          (needs playwright, eg. NODE_PATH=...)
const { chromium } = require('playwright');
const fs = require('fs');
const assert = require('assert');

const HTML = fs.readFileSync(__dirname + '/../src/assets/index.html');
const EVIL = '<img src=x onerror="window.pwned=1">Evil';

(async () => {
    const browser = await chromium.launch();
    const page = await browser.newPage();
    let saved = null;
    await page.route('http://device.test/**', route => {
        const url = new URL(route.request().url());
        const json = body => route.fulfill({ contentType: 'application/json', body: JSON.stringify(body) });
        if (url.pathname === '/') return route.fulfill({ contentType: 'text/html', body: HTML });
        if (url.pathname === '/api/settings' && route.request().method() === 'POST') {
            saved = JSON.parse(route.request().postData());
            return json({ status: 'ok' });
        }
        if (url.pathname === '/api/settings') {
            // as the device sends them: without the WiFi password
            return json({ WIFI_SSID: 'home', API_URL: 'http://api.test', STATION_ID: 1,
                          FILTERED: ['Bus "X" <b>'], WALK_DELAY: 0 });
        }
        route.abort();
    });
    await page.route('http://api.test/**', route => {
        const url = new URL(route.request().url());
        const cors = { 'access-control-allow-origin': '*' };
        if (url.pathname === '/locations') {
            return route.fulfill({ headers: cors, contentType: 'application/json',
                body: JSON.stringify([{ type: 'stop', id: '<b>7</b>', name: EVIL }]) });
        }
        route.fulfill({ headers: cors, status: 404, body: '{}' });
    });
    page.on('dialog', d => { throw new Error('dialog: ' + d.message()); });
    await page.addInitScript(() => sessionStorage.setItem('session', 'x'));
    await page.goto('http://device.test/');
    await page.waitForSelector('#filtered-container input');

    // the filter value survives quotes and markup
    assert.strictEqual(await page.inputValue('#filtered-container input'), 'Bus "X" <b>');
    assert.strictEqual(await page.locator('#filtered-container b').count(), 0);

    // a search result with markup is text
    await page.fill('#station-search', 'evil');
    await page.waitForSelector('.search-result-name');
    assert.strictEqual(await page.textContent('.search-result-name'), EVIL);
    assert.strictEqual(await page.textContent('.search-result-id'), 'ID: <b>7</b>');
    assert.strictEqual(await page.locator('#search-results img, #search-results b').count(), 0);
    assert.strictEqual(await page.evaluate(() => window.pwned), undefined);

    // the password stays on the device unless it changes
    await page.click('#save-btn');
    await page.waitForFunction(() => document.getElementById('save-btn').textContent === 'Save Settings');
    assert(saved && !('WIFI_PASSWORD' in saved), JSON.stringify(saved));
    await page.fill('#wifi-password', 'secret');
    await page.click('#save-btn');
    await page.waitForFunction(() => document.getElementById('wifi-password').value === '');
    assert.strictEqual(saved.WIFI_PASSWORD, 'secret');
    await page.fill('#wifi-ssid', 'other');
    await page.click('#save-btn');
    await page.waitForFunction(() => document.getElementById('save-btn').textContent === 'Save Settings');
    assert.strictEqual(saved.WIFI_PASSWORD, '', 'a new network without a password is an open one');
    await page.click('#save-btn');
    await page.waitForTimeout(300);
    assert(!('WIFI_PASSWORD' in saved), 'the SSID is the saved one now');
    console.log('OK');
    await browser.close();
})().catch(e => { console.error(e); process.exit(1); });
