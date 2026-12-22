// A minimal QR encoder for the two-step setup: always version 6-L (41 x 41, up to 134 bytes), mask 0.
// Drawn here because the secret must never go to an online QR service. host/totp.go keeps the text short enough.
const SIZE = 41, BLOCKS = 2, DATA = 68, ECC = 18, MAX_BYTES = 134;
const FORMAT = 0b111011111000100;                  // level L, mask 0, with its error correction

const EXP = new Uint8Array(510), LOG = new Uint8Array(256);
for (let i = 0, x = 1; i < 255; i++) { EXP[i] = EXP[i + 255] = x; LOG[x] = i; x = x << 1 ^ (x & 128 ? 0x11d : 0); }
const mul = (a, b) => (a && b ? EXP[LOG[a] + LOG[b]] : 0);

function eccOf(data) {
  let gen = [1];
  for (let i = 0; i < ECC; i++) {
    const next = new Array(gen.length + 1).fill(0);
    gen.forEach((g, j) => { next[j] ^= g; next[j + 1] ^= mul(g, EXP[i]); });
    gen = next;
  }
  const rem = [...data, ...new Array(ECC).fill(0)];
  for (let i = 0; i < data.length; i++) { const f = rem[i]; gen.forEach((g, j) => { rem[i + j] ^= mul(g, f); }); }
  return rem.slice(data.length);
}

/** @returns {number[][]} rows of 0/1 (1 = dark), without the quiet zone */
export function qrMatrix(text) {
  const bytes = new TextEncoder().encode(text);
  if (bytes.length > MAX_BYTES) throw new Error('Text too long for the QR code');
  const bits = [];
  const put = (v, n) => { for (let i = n - 1; i >= 0; i--) bits.push(v >> i & 1); };
  put(4, 4); put(bytes.length, 8); bytes.forEach((b) => put(b, 8)); put(0, 4);
  for (let pad = 0xec; bits.length < BLOCKS * DATA * 8; pad ^= 0xec ^ 0x11) put(pad, 8);
  const words = [];
  for (let i = 0; i < bits.length; i += 8) words.push(parseInt(bits.slice(i, i + 8).join(''), 2));
  const blocks = [words.slice(0, DATA), words.slice(DATA)], ecc = blocks.map(eccOf);
  const out = [];
  for (let i = 0; i < DATA; i++) for (const b of blocks) out.push(b[i]);
  for (let i = 0; i < ECC; i++) for (const e of ecc) out.push(e[i]);

  const m = Array.from({ length: SIZE }, () => new Array(SIZE).fill(-1));
  const square = (cy, cx, r, dark) => {
    for (let y = -r; y <= r; y++) for (let x = -r; x <= r; x++) {
      if (m[cy + y] && m[cy + y][cx + x] !== undefined) m[cy + y][cx + x] = dark(Math.max(Math.abs(x), Math.abs(y)));
    }
  };
  for (const [y, x] of [[3, 3], [3, SIZE - 4], [SIZE - 4, 3]]) square(y, x, 4, (d) => +(d !== 2 && d !== 4));
  square(34, 34, 2, (d) => +(d !== 1));
  for (let i = 8; i < SIZE - 8; i++) m[6][i] = m[i][6] = +(i % 2 === 0);
  m[SIZE - 8][8] = 1;
  for (let i = 0; i < 15; i++) {
    const b = FORMAT >> i & 1;
    m[i < 6 ? i : i < 8 ? i + 1 : SIZE - 15 + i][8] = b;
    m[8][i < 8 ? SIZE - 1 - i : i < 9 ? 7 : 14 - i] = b;
  }
  let n = 0;
  for (let right = SIZE - 1, up = true; right > 0; right -= 2, up = !up) {
    if (right === 6) right--;                      // the timing column
    for (let k = 0; k < SIZE; k++) for (const x of [right, right - 1]) {
      const y = up ? SIZE - 1 - k : k;
      if (m[y][x] !== -1) continue;
      const bit = n < out.length * 8 ? out[n >> 3] >> (7 - (n & 7)) & 1 : 0;
      n++;
      m[y][x] = bit ^ +((x + y) % 2 === 0);
    }
  }
  return m;
}

/** An <svg> of the code with its quiet zone, always dark on white so every camera reads it. */
export function qrSvg(text) {
  const NS = 'http://www.w3.org/2000/svg', box = SIZE + 8;
  const svg = document.createElementNS(NS, 'svg'), bg = document.createElementNS(NS, 'rect'), path = document.createElementNS(NS, 'path');
  svg.setAttribute('viewBox', `0 0 ${box} ${box}`);
  svg.setAttribute('shape-rendering', 'crispEdges');
  bg.setAttribute('width', box); bg.setAttribute('height', box); bg.setAttribute('class', 'qr-bg');
  let d = '';
  qrMatrix(text).forEach((row, y) => row.forEach((v, x) => { if (v) d += `M${x + 4} ${y + 4}h1v1h-1z`; }));
  path.setAttribute('d', d); path.setAttribute('class', 'qr-ink');
  svg.append(bg, path);
  return svg;
}
