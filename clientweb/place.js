// Every device is a place: a landscape drawn from the fingerprint of its key, so one key gives the same view on every
// device. It is there to recognise a device and to show whether it is awake. It is NOT a security check: there are only
// 1536 views, so the app compares keys and people compare the characters of the fingerprint. No DOM in this file.
//
// All shapes stand in one drawing: (0,0) is the middle of the horizon, x -300..300, y -320..520. A picture of any size is
// a window onto it whose short side is 200 units; sun and landmark always fit in.

const PAL = [   // sky, far land, near land, ink. FROZEN with LANDS, MARKS and traits(): else a device changes its view.
  ['coral', '#f0825c', '#c94f5c', '#7a2b4e', '#351930'], ['teal', '#38a3ab', '#9ed9cc', '#17606c', '#0a2e3a'],
  ['green', '#cdebcb', '#5fa96b', '#24694c', '#0a3230'], ['blue', '#3c6cc2', '#8fade8', '#2a4286', '#141f4a'],
  ['orange', '#8fd3d1', '#eb9a4f', '#b9542a', '#482014'], ['violet', '#e3d3f5', '#a888da', '#5e3f97', '#2a1b4c'],
  ['pink', '#f9b9cb', '#db6393', '#86306a', '#38132e'], ['snowy', '#6fafdb', '#f4fafb', '#a9c6d8', '#2c4f6b'],
  ['olive', '#f0e7be', '#b9b75e', '#6b6c2e', '#2f341a'], ['straw', '#4e9bd6', '#ebd9a6', '#b98b45', '#4d3518'],
  ['grey-blue', '#ffd0a6', '#7f9ab0', '#2f5778', '#10273f'], ['brick', '#f3e7da', '#d97b5e', '#8c3b28', '#371411'],
];
const LANDS = ['mountain', 'desert', 'sea', 'forest', 'dunes', 'fields', 'canyon', 'river'];
const MARKS = ['lighthouse', 'windmill', 'house', 'castle', 'tent', 'treehouse', 'igloo', 'big wheel'];
const SUN = '#ffc21a', PAPER = '#fff7e3', MOON = '#dce6f2';

/** What the view of a fingerprint ("3F9A 1C07 …") is made of; null without one: a device never reached has no view. */
export function traits(fp) {
  const h = String(fp || '').replace(/ /g, '');
  if (!/^[0-9a-f]{12,}$/i.test(h)) return null;
  const b = [0, 1, 2, 3, 4, 5].map((i) => parseInt(h.slice(i * 2, i * 2 + 2), 16));
  return { land: b[0] % 8, pal: (b[1] * 256 + b[2]) % 12, mark: b[4] % 8, flip: b[5] & 1 };
}
/** The view in words, to compare on the phone: "a blue sea with a lighthouse on the left". */
export function words(fp) {
  const t = traits(fp);
  if (!t) return '';
  const land = LANDS[t.land], many = /s$/.test(land), col = PAL[t.pal][0], mark = MARKS[t.mark], an = (w) => (/^[aeiou]/.test(w) ? 'an ' : 'a ') + w;
  return (many ? col + ' ' + land : an(col + ' ' + land)) + ' with ' + an(mark) + ' on the ' + (t.flip ? 'left' : 'right');
}

const rgb = (h) => [1, 3, 5].map((i) => parseInt(h.slice(i, i + 2), 16));
const hex = (a) => '#' + a.map((v) => Math.round(v).toString(16).padStart(2, '0')).join('');
const mix = (a, b, t) => { const y = rgb(b); return hex(rgb(a).map((v, i) => v + (y[i] - v) * t)); };
const dusk = (h) => { const [r, g, b] = rgb(h); return hex([0.27 * r + 4, 0.31 * g + 9, 0.4 * b + 30]); };
const P = (d, f, cls = '') => '<path d="' + d + '" fill="' + f + '"' + (cls && ` class="${cls}"`) + '/>';
const REST = 'V520H-300Z';   // down to the lower edge and back

function land(kind, far, near, ink, pap) {
  const o = [];
  switch (LANDS[kind]) {
    case 'mountain':
      o.push(P('M-300 -8L-190 -46L-120 -6L300 -20' + REST, far), P('M-108 40L26 -112L180 40Z', far), P('M26 -112L180 40H70L38 -4L52 -38L30 -62Z', near),
        P('M26 -112L-2 -80L10 -72L18 -84L30 -62L44 -72L58 -80Z', pap), P('M-300 22L-60 34L300 14' + REST, mix(near, ink, 0.25)));
      break;
    case 'desert':
      o.push(P('M-300 -4H-178L-170 -40H-112L-104 -4H300' + REST, far), P('M-6 0L4 -44H18L26 -78H132L142 -44H160L172 0Z', far),
        P('M104 0L96 -78H132L142 -44H160L172 0Z', near), P('M-300 6H300' + REST, near));
      break;
    case 'sea':
      o.push(P('M-300 0H300' + REST, far));
      for (let i = 0; i < 6; i++) { const y = 9 + i * i * 3.4 + i * 3, w = 10 + i * 9, d = 1.5 + i * 0.6; o.push(P(`M${-52 - w} ${y}L-52 ${y - d}L${-52 + w} ${y}L-52 ${y + d}Z`, pap)); }
      o.push(P('M6 62L24 44L44 40L88 38L118 50L150 72L300 96V520H-60L-20 90Z', near));
      break;
    case 'forest': {
      let s = 7;
      const row = (y, h, f, step, from) => {
        let d = '';
        for (let x = from - 300; x < 310; x += step) { s = s * 16807 % 2147483647; const t = h * (0.72 + 0.28 * s / 2147483647); d += `M${x - step * 0.62} ${y}L${x} ${(y - t).toFixed(1)}L${x + step * 0.62} ${y}Z`; }
        o.push(P(d + `M-300 ${y - 1}H300` + REST, f));
      };
      row(6, 62, far, 27, 0); row(40, 58, near, 35, 9);
      break;
    }
    case 'dunes':
      o.push(P('M-300 -10Q-180 -40 -60 -8T300 -30' + REST, far), P('M-300 70C-160 60 -60 40 20 -52C60 -10 60 40 -10 80C-60 110 -90 160 -80 520H-300Z', far),
        P('M20 -52C60 -10 60 40 -10 80C-60 110 -90 160 -80 520H300V0C200 0 90 -10 20 -52Z', near));
      break;
    case 'fields':
      o.push(P('M-300 -16Q-200 -30 -90 -14T300 -26' + REST, near), P('M-300 0H300' + REST, far));
      for (let i = -9; i < 14; i++) o.push(P(`M-52 0L${-52 + i * 62} 520H${-21 + i * 62}Z`, near));
      break;
    case 'canyon':
      o.push(P('M-300 -10L300 -14' + REST, mix(far, pap, 0.45)), P('M-300 -104H-108L-100 -60L-88 -56L-80 0L-64 8L-50 60L-300 90Z', far),
        P('M300 -92H34L26 -52L12 -46L4 6L-14 14L-30 70L300 90Z', near), P('M300 -92H34L30 -72H300Z', mix(near, ink, 0.3)), P('M-300 58L300 52' + REST, mix(near, ink, 0.45)));
      break;
    default:   // river
      o.push(P('M-300 -12Q-150 -44 -20 -10T300 -34' + REST, near), P('M-300 0H300' + REST, far),
        P('M-58 0C-20 10 -100 18 -80 30C-50 48 40 46 0 84C-40 120 -160 130 -140 520H40C20 150 130 130 110 84C90 46 -30 44 -44 30C-54 18 0 10 -46 0Z', pap));
  }
  return o.join('');
}

/** The landmark: bright on the side of the sun, dark on the other, with one long shadow. lamp: the colour of its window. */
function mark(kind, near, ink, pap, lamp) {
  let c = '', foot = [-9, 9];
  switch (MARKS[kind]) {
    case 'lighthouse':
      c = P('M-13 0L-8 -82H8L13 0Z', pap) + P('M2 0L1 -82H8L13 0ZM-11.6 -22L-10.4 -42H1.6L2 -22ZM-9.7 -56L-8.8 -70H1.2L1.4 -56ZM-11 -82H11V-86H-11ZM-9 -100L0 -109L9 -100Z', ink) + P('M-6 -86H6V-100H-6Z', lamp, 'lamp');
      break;
    case 'windmill':
      foot = [-15, 15];
      c = P('M-16 0L-10 -62L0 -72L10 -62L16 0Z', pap) + P('M3 0L2 -70L10 -62L16 0Z', ink) + P('M-6 -24H1V-36H-6Z', lamp, 'lamp') + '<g transform="translate(0 -62) rotate(27)"><g class="turn">'
        + [0, 90, 180, 270].map((a) => `<g transform="rotate(${a})">` + P('M2 -12H15V-50H2Z', pap) + P('M-2 0H2V-50H-2ZM2 -12H15V-14H2ZM2 -26H15V-28H2ZM2 -39H15V-41H2Z', ink) + '</g>').join('') + '</g></g>';
      break;
    case 'house':
      foot = [-28, 30];
      c = P('M-28 0V-38L-8 -70L12 -38V0Z', pap) + P('M12 0V-38L-8 -70H22L42 -38V0ZM20 -84H30V-66H20Z', ink) + P('M-15 -16H-1V-34H-15Z', lamp, 'lamp');
      break;
    case 'castle':
      foot = [-26, 30];
      c = P('M-28 0V-52H-22V-46H-16V-52H-10V-46H-4V-52H2V0Z', pap) + P('M2 0V-88H9V-80H15V-88H21V-80H27V-88H34V0ZM-19 0V-14Q-13 -24 -7 -14V0Z', ink) + P('M13 -50V-60Q18 -68 23 -60V-50Z', lamp === ink ? pap : lamp, 'lamp');
      break;
    case 'tent':
      foot = [-34, 36];
      c = P('M-40 0L-4 -74L18 0Z', pap) + P('M-4 -74L44 0H18ZM-5 -86H-3V-72H-5ZM-3 -86L14 -80L-3 -75Z', ink) + P('M-20 0L-6 -44L4 0Z', lamp, 'lamp');
      break;
    case 'treehouse':
      foot = [-7, 8];
      c = P('M-7 0L-4 -50H5L9 0Z', ink) + [[2, -74, 33], [-22, -58, 19], [27, -56, 18]].map(([x, y, r]) => `<circle cx="${x}" cy="${y}" r="${r}" fill="${ink}"/>`).join('')
        + P('M-18 -46V-66L-2 -80L14 -66V-46ZM-22 -46H18V-42H-22Z', pap) + P('M-8 -50H4V-64H-8Z', lamp, 'lamp');
      break;
    case 'igloo':
      foot = [-40, 44];
      c = P('M-46 0C-46 -60 34 -64 40 0Z', pap) + P('M8 -46C28 -40 38 -22 40 0H22C24 -20 18 -36 8 -46ZM-34 0V-14Q-22 -32 -10 -14V0ZM-40 -26H4V-28.5H-40ZM-28 -40H10V-42.5H-28Z', ink) + P('M-28 0V-12Q-22 -22 -16 -12V0Z', lamp, 'lamp');
      break;
    default: {   // big wheel
      foot = [-20, 22];
      let s = '';
      for (let i = 0; i < 8; i++) {
        const x = Math.cos(i * Math.PI / 4), y = Math.sin(i * Math.PI / 4);
        s += `<path d="M0 0L${(38 * x).toFixed(1)} ${(38 * y).toFixed(1)}" stroke="${pap}" stroke-width="2.5"/><circle cx="${(40 * x).toFixed(1)}" cy="${(40 * y).toFixed(1)}" r="7" fill="${ink}"/>`;
      }
      c = P('M-20 0L-3 -62H3L22 0H15L0 -50L-13 0Z', ink) + `<g transform="translate(0 -62)"><circle r="36" fill="none" stroke="${pap}" stroke-width="5"/><g class="turn">${s}</g><circle r="9" fill="${lamp}" class="lamp"/></g>`;
    }
  }
  return '<g transform="translate(56 50) scale(1.08)">' + P(`M${foot[0]} 0H${foot[1]}L${foot[1] + 100} 130H${foot[0] + 60}Z`, mix(near, ink, 0.62)) + c + '</g>';
}

/** The whole drawing, cropped to box "x y w h". night: asleep. lamp: somebody called it, a light is on. */
function draw(t, box, night, lamp, moon = true) {
  let [, sky, far, near, ink] = PAL[t.pal], pap = PAPER;
  if (night) { [sky, far, near, ink] = [sky, far, near, ink].map(dusk); pap = mix(far, PAPER, 0.42); }
  const orb = night && !moon ? '' : night ? P('M-44 -86A27 27 0 1 0 -26 -50A23 23 0 0 1 -44 -86Z', MOON) : `<circle class="sun" cx="-52" cy="-60" r="28" fill="${SUN}"/>`;
  return `<svg xmlns="http://www.w3.org/2000/svg" class="${night ? 'night' : 'day'}" viewBox="${box}" preserveAspectRatio="xMidYMid slice" aria-hidden="true"><g${t.flip ? ' transform="scale(-1 1)"' : ''}>`
    + P('M-300 -320H300V520H-300Z', sky) + orb + land(t.land, far, near, ink, pap) + mark(t.mark, near, ink, pap, lamp ? SUN : ink) + '</g></svg>';
}
/** No view yet: an empty horizon with the place of the sun. Drawn in the colour of the text around it. */
const empty = (box) => `<svg xmlns="http://www.w3.org/2000/svg" class="fog" viewBox="${box}" preserveAspectRatio="xMidYMid slice" aria-hidden="true"><g fill="none" stroke="currentColor" stroke-width="2" stroke-dasharray="7 6"><path d="M-300 0H300"/><circle cx="0" cy="-60" r="28"/></g></svg>`;

/** The view of a device as SVG text for a picture of w x h pixels. night: off. lamp: it was called. moon false: nobody knows yet. */
export function scene(fp, w, h, { night = false, lamp = false, moon = true } = {}) {
  const u = (w < h ? 232 : 200) / Math.min(w, h), t = traits(fp);      // an upright picture shows a little more, or it cuts the landmark
  const box = [-w * u / 2, -h * 0.6 * u, w * u, h * u].map((v) => +v.toFixed(1)).join(' ');
  return t ? draw(t, box, night, lamp, moon) : empty(box);
}
export const MASTER = { x: -300, y: -320, w: 600, h: 840 };
/** The whole drawing, for the picture that fills the window (stage.js cuts it there). */
export function master(fp, night) { const t = traits(fp), box = '-300 -320 600 840'; return t ? draw(t, box, night, false) : empty(box); }
