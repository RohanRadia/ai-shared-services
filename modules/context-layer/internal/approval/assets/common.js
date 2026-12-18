// Shared helpers. No third-party code, no inline script (CSP script-src 'self').
(function () {
  'use strict';
  function dec(s) {
    s = s.replace(/-/g, '+').replace(/_/g, '/');
    while (s.length % 4) { s += '='; }
    var bin = atob(s), a = new Uint8Array(bin.length);
    for (var i = 0; i < bin.length; i++) { a[i] = bin.charCodeAt(i); }
    return a.buffer;
  }
  function enc(buf) {
    var a = new Uint8Array(buf), s = '';
    for (var i = 0; i < a.length; i++) { s += String.fromCharCode(a[i]); }
    return btoa(s).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '');
  }
  function post(path, body) {
    return fetch(path, {
      method: 'POST', credentials: 'same-origin', cache: 'no-store',
      headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body)
    });
  }
  function say(el, text, cls) { el.textContent = text; el.className = cls || ''; }
  var messages = {
    request_expired: 'This request has expired. Ask for a new one.',
    request_used: 'This request was already used.',
    request_refused: 'This request is closed after too many failed attempts.',
    request_superseded: 'A newer request replaced this one.',
    nonce_mismatch: 'This link is not valid. Use the link from the card.',
    nonce_invalid: 'This link is incomplete. Use the full link from the card.',
    hash_mismatch: 'The draft changed after it was requested. Ask for a new request.',
    draft_changed: 'The draft changed after it was requested. Ask for a new request.',
    channel_disabled: 'Sending is switched off for this channel.',
    class_a_gate_closed: 'This class of message is not open for sending.',
    class_a_not_eligible: 'The recipient is no longer eligible.',
    no_passkey: 'No passkey is enrolled.',
    credential_revoked: 'That passkey has been revoked.',
    assertion_invalid: 'The passkey check failed.',
    rate_limited: 'Too many attempts. Wait a minute.',
    unavailable: 'The service is unavailable. Try again.'
  };
  function describe(code) { return messages[code] || 'Not approved.'; }
  window.ctxApproval = { dec: dec, enc: enc, post: post, say: say, describe: describe };
})();
