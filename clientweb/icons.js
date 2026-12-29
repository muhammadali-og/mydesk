// Icons of the session tools: one set, 24 x 24, drawn with the current text colour (style.css ".tool svg"). Always with a word.
const PATHS = {
  keyboard: 'M3 6h18v12H3zM7 10h.01M11 10h.01M15 10h.01M18 10h.01M8 14h8',
  keys: 'M4 4h7v7H4zM13 13h7v7h-7zM7.5 14v6M4.5 17h6M14 7.5h5',
  touch: 'M9 12V5h3v6l6 2v3l-2 5H9l-4-6 2-1z',
  trackpad: 'M3 5h18v14H3zM3 15h18M12 15v4',
  rightclick: 'M7 3h10v18H7zM7 10h10M12 3v7M14.5 6.5h.01',
  draw: 'M4 20l1-5L16 4l4 4L9 19zM13 7l4 4',
  monitor: 'M3 4h18v12H3zM8 20h8M12 16v4',
  quality: 'M4 20v-5M10 20V11M16 20V7M22 20V3',
  refresh: 'M20 12a8 8 0 1 1-2.5-5.8M20 3v5h-5',
  zoom: 'M4 9V4h5M20 9V4h-5M4 15v5h5M20 15v5h-5',
  fullscreen: 'M3 5h18v14H3zM7 12V9h3M17 12v3h-3',
  stretch: 'M3 5h18v14H3zM7 12h10M9 9.5L6.5 12L9 14.5M15 9.5l2.5 2.5L15 14.5',
  rotate: 'M8 3h8v18H8zM2 9a10 10 0 0 1 3-4.5M5 8V4.5H1.5M22 15a10 10 0 0 1-3 4.5M19 16v3.5h3.5',
  eye: 'M2 12c3-5 6-7 10-7s7 2 10 7c-3 5-6 7-10 7s-7-2-10-7zM12 9.5a2.5 2.5 0 1 1 0 5 2.5 2.5 0 0 1 0-5z',
  sound: 'M4 9v6h4l5 4V5L8 9zM17 9a4 4 0 0 1 0 6M19.5 6.5a8 8 0 0 1 0 11',
  clip: 'M6 5h12v16H6zM9 3h6v4H9zM9 12h6M9 16h4',
  files: 'M3 6h7l2 3h9v10H3z',
  chat: 'M4 5h16v11H11l-4 4v-4H4z',
  record: 'M12 5a7 7 0 1 1 0 14 7 7 0 0 1 0-14zM12 10a2 2 0 1 1 0 4 2 2 0 0 1 0-4z',
  info: 'M3 12h4l3-7 4 14 3-7h4',
  match: 'M3 4h18v12H3zM8 20h8M7 12V8h4M17 8v4h-4',
  system: 'M5 3h14v18H5zM9 7h6M9 11h6M9 17h.01',
  power: 'M12 3v9M7 6.5a8 8 0 1 0 10 0',
  privacy: 'M3 4h18v12H3zM8 20h8M3 16L21 4',
  swap: 'M4 8h15M15 4l4 4-4 4M20 16H5M9 12l-4 4 4 4',
  back: 'M15 5l-7 7 7 7',
  more: 'M6 11.5v1M12 11.5v1M18 11.5v1',
  close: 'M5 5l14 14M19 5L5 19',
};
const NS = 'http://www.w3.org/2000/svg';
export function icon(name) {
  const s = document.createElementNS(NS, 'svg');
  s.setAttribute('viewBox', '0 0 24 24');
  s.setAttribute('aria-hidden', 'true');
  const p = document.createElementNS(NS, 'path');
  p.setAttribute('d', PATHS[name]);
  s.appendChild(p);
  return s;
}
