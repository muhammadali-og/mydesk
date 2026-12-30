# How MyDesk looks and behaves

One interface (`clientweb/`) for the browser, the Windows window and the Android app. Read this before changing it.

## 1. Direction
Every device is a place. The fingerprint of a device's key draws a landscape: one land, one landmark, twelve sets of colours. Sun and day: it is on. Moon and night: it is off. Everything else is plain: quiet surfaces, one readable typeface, ordinary words. The landscape is the only picture and the sun the only bright colour, so both always mean something. While connecting the sun travels the road from this device to the other one: it is on its way.

- It appears large on Home, in the Address book, while connecting and signing in, and in the warning about a changed key. It appears small wherever a device you know is named: the notice about who is here, Sessions, trusted devices, the menu of a session, and this device at the head of Settings.
- It never appears on a request to connect, nor for a device that is not in the address book, nor on the picture of a running session.
- It helps to recognise a device. It proves nothing: there are 1536 views. The app compares keys, people compare the fingerprint, and Home says where to find it: "Fingerprint" stands on this device's own picture.
- `place.js` is frozen: a change there gives every device a new look. `place.test.mjs` watches it.

## 2. Colour
Tokens in `style.css`, one set for light, one for dark, following the device or Settings > Look (`look.js`: like this device, day, night; kept on this device only). A running session always uses the dark set. So does the small bar on the PC that is controlled (`host/sessionbar_windows.go`).
- Yellow (`--sun`) means "on", nothing else: the sun, the state mark, a switch that is on. Always a fill, with an ink edge on light surfaces, and always with a word.
- The main button is the text colour with the surface colour as its text. So is everything that is chosen or held down.
- Red means trouble or a loss, and always comes with words. There is no green, no blue, no amber.

## 3. Type
Atkinson Hyperlegible Next (in the app, 48 kB), the system's typeface as fallback. Sizes 12, 14, 16, 18, 26, 32. Weights 400, 600, 700. Figures of equal width for IDs, times and measurements. Fingerprints and codes in the system's monospace.

## 4. Space
4, 8, 12, 16, 24, 32. Things to press are at least 44 high. The content is at most 1240 wide.

## 5. Shape and depth
Corners: 10 px on fields, buttons and rows (`--r`), 16 px on cards and pictures (`--r-card`), 6 px on small things inside them (`--r-s`), 20 px on the sign-in card and the phone's sheets. Round is only what is round by nature: the sun, a switch, the movable button. One shadow, on dialogs and what lies over a picture.

## 6. Parts
- **Settings**: one topic at a time. Left this device and the topics, each with what it is set to now, so most questions are answered without opening anything; right the topic. On a phone the list is the page and a topic slides over it. A row is: tile with a sign, name in bold, one line of what it does, the switch or button at the right. What is used once a year (password, two-step codes, servers) is folded and says its state. What throws people out or ends MyDesk stands last.
- **The way there** (connecting): this device, the road, the other device, and the four steps in words. The step that runs has a dashed ring, the one that failed is red and says what to do.
- **Status of a connection**: three bars of signal, one word, the delay, the time. The same in the bar, in the menu and in Connection. Bars never stand without the word. Measuring is a word too, not an empty sign.
- **Menu of a session** (three lines, which become an X): first the connection, which opens its details; then rows for what opens something, tiles for what switches or acts at once. A tile that is on is filled.
- **State mark**: disc = on, crescent = off, dashed ring = not known. 12 px, always with its word.
- **Someone is here**: the only notice in the main colour turned round (`.notice.live`), with the yellow mark. What they can do comes first, their message stands on a line of its own. The number on Sessions counts people, never messages.
- **A question that lets somebody in**: Reject is the filled button and has the focus, the two yes buttons are quiet. How many more are waiting stands above everything.
- **Support code**: as large as the ID, in a row of its own, because it is read out loud.
- **Last use** is always written "Used 2 days ago": beside "Online" a bare "2 days ago" reads like a contradiction. Getting in without typing one is "No password needed", never "No password".
- **Place card**: picture, name, state, last use. The whole card connects. "Wake" lies on the picture. Everything else is behind "…".
- **Dialog**: `ask()` in `util.js` replaces the browser's own question boxes. The button says what it does ("Disconnect"), never "OK".
- **Bar on the controlled PC**: what they can do, since when and who, Open, Disconnect. It slides in once, stays above everything and can be dragged.
- **Session bar**: above the picture on a computer, below and above it on an upright phone, beside it on a sideways phone, never on the picture unless it fills the screen. Then a small mark opens it.
- **Notice**: one at a time over the picture; what lasts wins over what passes.

## 7. Motion
Only `transform`, `opacity` and, for marks that stretch, `clip-path`. Two exceptions, both measured without a missed frame: the width of the side bar (the page beside it has to make room) and the change of day and night (blur and a soft mask). Every movement can be interrupted and goes on from where it is. Nothing moves for decoration, nothing holds up the picture of the other device. With "reduce motion" everything fades in 120 ms.

| What | In | Out |
| --- | --- | --- |
| Card of a device grows into the window and back | 440 | 320 |
| Sign-in card | 220, after 240 | with the place |
| Place lifts off the first remote picture | – | 220 |
| While connecting the landmark lives: sails turn, a window blinks | loop | at once |
| Device wakes: a light, then sunrise | 200, 1400 | 300 |
| Device goes off | 600 | – |
| The sun on the road, one step | 600 | – |
| "Connected" card, then into the bar | 420 | 340 |
| Mark of the chosen tab or topic: stretches, then follows | 360 | 360 |
| A page arrives: its title rises, blocks follow 30 ms apart | 380, 300 | at once |
| Day and night: the new light spreads from where you pressed, soft at its edge, out of focus until it is there, a glow (sun or moon) ahead of it | 900 | – |
| Side bar folds to its pictures and back: its real width moves, words fade | 320 | 320 |
| Three lines become an X | 300 | 300 |
| Menu: rows follow each other | 280 | with the menu |
| Panel in the menu, to the right in, to the left back | 280 | 280 |
| Bar on the controlled PC | 260 | at once |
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
