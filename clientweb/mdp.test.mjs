// Interop test client, driven by host/mdp_test.go:
//   node mdp.test.mjs <ws-url> <serverPubB64> <password>
import { mdpWaitPaired, mdpClientHandshake, mdpPasswordProof, mdpDecodeJSON, mdpDeriveID, INNER_JSON, INNER_FRAME } from './mdp.js';

const [url, serverPub, password] = process.argv.slice(2);
const ws = new WebSocket(url);
ws.binaryType = 'arraybuffer';
await new Promise((res, rej) => { ws.onopen = res; ws.onerror = () => rej(new Error('ws error')); });
await mdpWaitPaired(ws);
const { channel, hello, th, fingerprint } = await mdpClientHandshake(ws, { serverPub, name: 'node-test' });

const got = [];
const done = new Promise((resolve, reject) => {
  channel.onclose = (e) => reject(e || new Error('closed early'));
  channel.onmessage = (inner, payload) => {
    if (inner === INNER_JSON) {
      const m = mdpDecodeJSON(payload);
      got.push(m.t);
      if (m.t === 'auth_ok') {
        for (let i = 0; i < 20; i++) channel.sendJSON({ t: 'chat', text: 'msg ' + i + ' ✓' });
      }
      if (m.t === 'chat' && m.text === 'echo:msg 19 ✓') resolve();
      if (m.t === 'auth_fail') reject(new Error('auth failed'));
    } else if (inner === INNER_FRAME) {
      got.push('frame' + payload.length);
    }
  };
});
channel.sendJSON({ t: 'auth', mode: 'password', proof: await mdpPasswordProof(password, hello.auth.salt, hello.auth.iter, th) });
await done;
console.log('OK', fingerprint, got.slice(0, 4).join(','), 'msgs=' + got.length, 'id=' + await mdpDeriveID(hello.pub));
channel.close();
process.exit(0);
