const assert = require('node:assert/strict');
const { randomBytes } = require('node:crypto');
const [playwright, executablePath, origin, target, password, certificateKey] = process.argv.slice(2);
const { chromium } = require(playwright);

async function run() {
  const browser = await chromium.launch({ executablePath, headless: true, args: [`--ignore-certificate-errors-spki-list=${certificateKey}`] });
  try {
    const context = await browser.newContext();
    const page = await context.newPage();
    page.setDefaultTimeout(6000);
    const provider = 'browser-oidc';
    const api = '/api/admin/auth/providers/verifications';
    const cookieName = '__Host-coyote_recovery_test';
    await page.goto(`${origin}/auth/recovery/login`);
    await page.locator('[name=username]').fill('recovery');
    await page.locator('[name=password]').fill(password);
    const loginResponse = page.waitForResponse(response => response.request().method() === 'POST' && response.url() === `${origin}/auth/recovery/login`);
    await page.getByRole('button', { name: 'Sign in' }).click();
    assert.equal((await loginResponse).status(), 303, 'recovery login POST');
    await page.waitForURL('**/settings/authentication-providers');
    const session = (await context.cookies(origin)).find(cookie => cookie.name === cookieName);
    assert.equal(session?.sameSite, 'Strict');
    assert.ok(session.secure && session.httpOnly);

    const call = (path, method, body) => page.evaluate(async ({ path, method, body }) => {
      const response = await fetch(path, { method, headers: { 'content-type': 'application/json' }, body: JSON.stringify(body) });
      return { status: response.status, data: (await response.json()).data };
    }, { path, method, body });
    const candidate = await call(api, 'POST', {
      kind: 'repair_catalog', expected_revision: 0,
      providers: [{ id: provider, label: 'Browser OIDC', kind: 'oidc', issuer: 'https://identity.example', client_id: 'browser' }],
      credentials: { [provider]: { action: 'replace', client_secret: 'synthetic secret' } },
      target: { user_id: target, registration_id: provider, issuer: 'https://identity.example', subject: 'browser-subject' },
    });
    assert.equal(candidate.status, 201);
    const id = candidate.data.id;
    const begin = async () => {
      const result = await call(`${api}/${id}/providers/${provider}/authorize`, 'POST');
      assert.equal(result.status, 200);
      return new URL(result.data.authorization_url);
    };
    const authorization = await begin();
    assert.equal(authorization.hostname, 'localhost');
    const callback = new URL(`/auth/callback/${provider}`, origin);
    callback.searchParams.set('state', authorization.searchParams.get('state'));
    callback.searchParams.set('code', 'synthetic-code');

    const foreignForm = new URL(authorization);
    foreignForm.hostname = new URL(origin).hostname;
    foreignForm.pathname = '/submit';
    await page.goto(foreignForm.href);
    const wrongOrigin = page.waitForResponse(response => response.request().method() === 'POST' && response.url().startsWith(`${origin}/auth/callback/`));
    await page.getByRole('button', { name: 'Submit' }).click();
    const rejection = await wrongOrigin;
    assert.equal(rejection.status(), 403);
    const rejectedHeaders = await rejection.request().allHeaders();
    assert.equal(rejectedHeaders.origin, foreignForm.origin);
    assert.ok(rejectedHeaders.cookie.includes(cookieName));
    assert.equal((await call(`${api}/${id}`, 'GET')).data.state, 'pending');

    const wrongProvider = new URL(callback);
    wrongProvider.pathname = '/auth/callback/wrong-provider';
    assert.equal((await page.goto(wrongProvider.href)).status(), 409);
    const binding = (await context.cookies(origin)).find(cookie => cookie.name.startsWith('__Host-coyote_provider_test_'));
    assert.equal(binding?.sameSite, 'Lax');
    await context.addCookies([{ ...binding, value: randomBytes(32).toString('base64url') }]);
    await page.goto(authorization.href);
    const wrongBinding = page.waitForResponse(response => response.url().startsWith(`${origin}/auth/callback/`));
    await page.getByRole('link', { name: 'Approve' }).click();
    assert.equal((await wrongBinding).status(), 409);

    const retry = await begin();
    const observed = [];
    page.on('response', response => {
      if (response.url().startsWith(`${origin}/auth/callback/`)) observed.push(response);
    });
    const completion = page.waitForResponse(response => response.url().startsWith(`${origin}/auth/callback/`) && response.request().method() === 'POST');
    await page.evaluate(destination => {
      const link = document.createElement('a');
      link.href = destination;
      link.textContent = 'Authorize';
      document.body.append(link);
    }, retry.href);
    await page.getByRole('link', { name: 'Authorize' }).click();
    await page.waitForURL(retry.href);
    await page.getByRole('link', { name: 'Approve' }).click();
    const post = await completion;
    assert.equal(post.status(), 303);
    const get = observed.find(response => response.request().method() === 'GET');
    assert.equal(get?.status(), 200);
    const getHeaders = await get.request().allHeaders();
    const postHeaders = await post.request().allHeaders();
    assert.equal(getHeaders['sec-fetch-site'], 'cross-site');
    assert.equal(getHeaders.referer, `${authorization.origin}/`);
    assert.match(getHeaders.cookie, /__Host-coyote_provider_test_/);
    assert.ok(!getHeaders.cookie.includes(cookieName));
    assert.equal(postHeaders.origin, origin);
    assert.equal(postHeaders['sec-fetch-site'], 'same-origin');
    assert.equal(postHeaders.referer, `${origin}/`);
    assert.ok(postHeaders.cookie.includes(cookieName));
    const setCookies = (await post.headersArray()).filter(header => header.name.toLowerCase() === 'set-cookie');
    assert.equal(setCookies.length, 1);
    assert.match(setCookies[0].value, /^__Host-coyote_provider_test_.*Max-Age=0/);
    await page.waitForURL('**/settings/authentication-providers#*');
    assert.equal((await call(`${api}/${id}`, 'GET')).data.state, 'verified');
    assert.equal((await context.cookies(origin)).find(cookie => cookie.name === cookieName).value, session.value);
    console.log('Strict cookie withheld on cross-site GET and sent on same-origin POST; invalid origin, binding and registration rejected.');
  } finally {
    await browser.close();
  }
}

run().catch(error => { console.error(error); process.exitCode = 1; });