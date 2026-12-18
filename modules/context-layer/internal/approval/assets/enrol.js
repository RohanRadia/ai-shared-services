(function () {
  'use strict';
  var c = window.ctxApproval;
  var btn = document.getElementById('enrol');
  var status = document.getElementById('status');
  var codeEl = document.getElementById('code');
  // The one-time token is in the fragment: never sent in a URL, never in a request log.
  var token = location.hash.slice(1);
  if (!btn) { return; }
  if (!window.PublicKeyCredential || !navigator.credentials) {
    c.say(status, 'This browser cannot create a passkey.', 'err');
    btn.disabled = true;
    return;
  }
  if (!token) { c.say(status, 'This link is incomplete.', 'err'); btn.disabled = true; return; }
  btn.addEventListener('click', function () {
    btn.disabled = true;
    c.say(status, 'Waiting for Face ID…', '');
    run().catch(function () { btn.disabled = false; c.say(status, 'Face ID did not complete. Try again.', 'err'); });
  });
  async function assertFirst(code) {
    // A token minted while a passkey already exists needs an existing passkey to sign first.
    var r = await c.post('/enrol/assert/begin', { token: token, code: code });
    var j = await r.json();
    if (!r.ok) { return false; }
    var pk = j.publicKey;
    pk.challenge = c.dec(pk.challenge);
    (pk.allowCredentials || []).forEach(function (a) { a.id = c.dec(a.id); });
    var cred = await navigator.credentials.get({ publicKey: pk });
    var resp = cred.response;
    var r2 = await c.post('/enrol/assert/finish', { token: token, assertion: {
      id: cred.id, rawId: c.enc(cred.rawId), type: cred.type,
      response: { clientDataJSON: c.enc(resp.clientDataJSON), authenticatorData: c.enc(resp.authenticatorData),
                  signature: c.enc(resp.signature), userHandle: resp.userHandle ? c.enc(resp.userHandle) : undefined },
      clientExtensionResults: cred.getClientExtensionResults ? cred.getClientExtensionResults() : {} } });
    return r2.ok;
  }
  async function run() {
    var code = codeEl ? codeEl.value : '';
    var r = await c.post('/enrol/begin', { token: token, code: code });
    var j = await r.json();
    if (!r.ok && j.code === 'assertion_required') {
      c.say(status, 'Use an existing passkey first…', '');
      if (!(await assertFirst(code))) { c.say(status, 'The existing passkey check failed.', 'err'); return; }
      r = await c.post('/enrol/begin', { token: token, code: code });
      j = await r.json();
    }
    if (!r.ok) {
      c.say(status, j.code === 'code_invalid' ? 'That code is not right.' : 'This enrolment link is not valid or has expired.', 'err');
      return;
    }
    var pk = j.publicKey;
    pk.challenge = c.dec(pk.challenge);
    pk.user.id = c.dec(pk.user.id);
    (pk.excludeCredentials || []).forEach(function (a) { a.id = c.dec(a.id); });
    var cred = await navigator.credentials.create({ publicKey: pk });
    var resp = cred.response;
    var credential = {
      id: cred.id, rawId: c.enc(cred.rawId), type: cred.type,
      response: {
        clientDataJSON: c.enc(resp.clientDataJSON), attestationObject: c.enc(resp.attestationObject),
        transports: resp.getTransports ? resp.getTransports() : []
      },
      clientExtensionResults: cred.getClientExtensionResults ? cred.getClientExtensionResults() : {}
    };
    var r2 = await c.post('/enrol/finish', { token: token, credential: credential });
    var j2 = await r2.json();
    if (r2.ok && j2.ok) {
      if (j2.remaining > 0) {
        btn.disabled = false;
        c.say(status, 'Passkey saved. You can add a backup passkey now (another device or a different authenticator).', 'ok');
        btn.textContent = 'Add a backup passkey';
      } else {
        c.say(status, 'Passkey saved. Enrolment is finished.', 'ok');
      }
      return;
    }
    c.say(status, 'The passkey was not saved.', 'err');
  }
})();
