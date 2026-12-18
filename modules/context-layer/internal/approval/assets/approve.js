(function () {
  'use strict';
  var c = window.ctxApproval;
  // /a/<unguessable token>: the token in the path is the request's address.
  var base = location.pathname.replace(/\/+$/, '');
  var btn = document.getElementById('approve');
  var status = document.getElementById('status');
  // The nonce lives in the URL fragment: a browser never sends it to the server, so it
  // is in no request log.
  var nonce = location.hash.slice(1);
  if (!btn) { return; }
  if (!window.PublicKeyCredential || !navigator.credentials) {
    c.say(status, 'This window cannot use a passkey, so this request cannot be approved here.', 'err');
    btn.disabled = true;
    return;
  }
  if (!nonce) {
    c.say(status, describe('nonce_invalid'), 'err');
    btn.disabled = true;
    return;
  }
  function describe(code) { return c.describe(code); }
  btn.addEventListener('click', function () {
    btn.disabled = true;
    c.say(status, 'Waiting for Face ID…', '');
    run().catch(function (e) {
      btn.disabled = false;
      if (e && (e.name === 'NotAllowedError' || e.name === 'NotSupportedError' || e.name === 'SecurityError')) {
        c.say(status, 'Face ID did not complete. Try again.', 'err');
      } else {
        c.say(status, describe('unavailable'), 'err');
      }
    });
  });
  async function run() {
    var r = await c.post(base + '/begin', { nonce: nonce });
    var j = await r.json();
    if (!r.ok) { btn.disabled = (j.code === 'request_used'); c.say(status, describe(j.code), 'err'); return; }
    var pk = j.publicKey;
    pk.challenge = c.dec(pk.challenge);
    (pk.allowCredentials || []).forEach(function (a) { a.id = c.dec(a.id); });
    var cred = await navigator.credentials.get({ publicKey: pk });
    var resp = cred.response;
    var assertion = {
      id: cred.id, rawId: c.enc(cred.rawId), type: cred.type,
      response: {
        clientDataJSON: c.enc(resp.clientDataJSON), authenticatorData: c.enc(resp.authenticatorData),
        signature: c.enc(resp.signature), userHandle: resp.userHandle ? c.enc(resp.userHandle) : undefined
      },
      clientExtensionResults: cred.getClientExtensionResults ? cred.getClientExtensionResults() : {}
    };
    var r2 = await c.post(base + '/approve', { nonce: nonce, assertion: assertion });
    var j2 = await r2.json();
    if (r2.ok && j2.ok) { c.say(status, 'Approved. The message is queued; it is sent only if sending is switched on.', 'ok'); return; }
    btn.disabled = (j2.code === 'request_used' || j2.code === 'request_expired');
    c.say(status, describe(j2.code), 'err');
  }
})();
