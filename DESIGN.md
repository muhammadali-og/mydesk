# How MyDesk looks and behaves

One interface (`clientweb/`) for the browser, the Windows window and the Android app. Read this before changing it.

## 1. Direction
Every device is a place. The fingerprint of a device's key draws a landscape: one land, one landmark, twelve sets of colours. Sun and day: it is on. Moon and night: it is off. Everything else is plain: quiet surfaces, one readable typeface, ordinary words. The landscape is the only picture and the sun the only bright colour, so both always mean something.

- It appears on Home, in the Address book, while connecting and signing in, and in the warning about a changed key.
- It never appears on a request to connect, in Settings or over a running session.
- It helps to recognise a device. It proves nothing: there are 1536 views. The app compares keys, people compare the fingerprint, and Home says where to find it: "Fingerprint" stands on this device's own picture.
- `place.js` is frozen: a change there gives every device a new look. `place.test.mjs` watches it.

## 2. Colour
Tokens in `style.css`, one set for light, one for dark, following the device. A running session always uses the dark set.
- Yellow (`--sun`) means "on", nothing else: the sun, the state mark, a switch that is on. Always a fill, with an ink edge on light surfaces, and always with a word.
- The main button is the text colour with the surface colour as its text. So is everything that is chosen or held down.
- Red means trouble or a loss, and always comes with words. There is no green, no blue, no amber.

## 3. Type
Atkinson Hyperlegible Next (in the app, 48 kB), the system's typeface as fallback. Sizes 12, 14, 16, 18, 26, 32. Weights 400, 600, 700. Figures of equal width for IDs, times and measurements. Fingerprints and codes in the system's monospace.

## 4. Space
4, 8, 12, 16, 24, 32. Things to press are at least 44 high. The content is at most 1240 wide.

## 5. Shape and depth
Corners 4 px on cards, fields and buttons. Pictures and the phone's sheets are square. Round is only what is round by nature: the sun, a switch, the movable button. One shadow, on dialogs and what lies over a picture.

## 6. Parts
- **State mark**: disc = on, crescent = off, dashed ring = not known. 12 px, always with its word.
- **Someone is here**: the only notice in the main colour turned round (`.notice.live`), with the yellow mark. What they can do comes first, their message stands on a line of its own. The number on Sessions counts people, never messages.
- **A question that lets somebody in**: Reject is the filled button and has the focus, the two yes buttons are quiet. How many more are waiting stands above everything.
- **Support code**: as large as the ID, in a row of its own, because it is read out loud.
- **Last use** is always written "Used 2 days ago": beside "Online" a bare "2 days ago" reads like a contradiction. Getting in without typing one is "No password needed", never "No password".
- **Place card**: picture, name, state, last use. The whole card connects. "Wake" lies on the picture. Everything else is behind "…".
- **Dialog**: `ask()` in `util.js` replaces the browser's own question boxes. The button says what it does ("Disconnect"), never "OK".
- **Session bar**: above the picture on a computer, below and above it on an upright phone, beside it on a sideways phone, never on the picture unless it fills the screen. Then a small mark opens it.
- **Notice**: one at a time over the picture; what lasts wins over what passes.

## 7. Motion
Only `transform` and `opacity`. Nothing moves for decoration, nothing holds up the picture of the other device. With "reduce motion" everything fades in 120 ms.

| What | In | Out |
| --- | --- | --- |
| Card of a device grows into the window and back | 440 | 320 |
| Sign-in card | 220, after 240 | with the place |
| Place lifts off the first remote picture | – | 220 |
| While connecting the landmark lives: sails turn, a window blinks | loop | at once |
| Device wakes: a light, then sunrise | 200, 1400 | 300 |
| Device goes off | 600 | – |
| Dialog | 240 | 150 |
| Side panel, phone sheet | 300, 400 | 200, 240 |
| List: a card moves, comes, goes | 220, 200 | 140 |
| Message at the bottom | 240 | 160 |
| Connection lost: the picture darkens | 300 | 160 |
| Button pressed, switch | 120, 220 | 120, 220 |
| Typing, searching, live numbers, the keyboard, the key warning | 0 | 0 |

## 8. Words
Short sentences a person would say. Name the device, say what happened, then what to do. "Leave" ends a session you started, "Disconnect" throws out a visitor. No "error", no "failed", no abbreviations, except where Settings needs the exact term.

A name that a stranger chose never begins a sentence and stands in quotes: "Someone can see and control this PC: “Pat”". What they write never replaces the words about who is here. A question that lets somebody in takes a yes only after it has been on screen for 0.7 s, and never changes under the pointer.

## 9. Do not
No glass, no gradients, no glow, no coloured side stripes, no pills, no icons without a word, no picture as decoration, no yellow for "press here", no third typeface, no third-party request.
