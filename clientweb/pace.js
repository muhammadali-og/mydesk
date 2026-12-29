// A file shares its channel with the mouse and the keys. So no more of it is
// under way than the line carries at once: when the answers begin to take longer
// than they need to, less is sent. (The same as host/fspace.go, which has the test bench.)
const KB = 1024, MIN = 32 * KB, START = 128 * KB, MAX = 2048 * KB;
const QUEUE = 80;                      // ms of file may wait in front of a mouse move

export class Pace {
  window = START; flight = 0; acked = 0; bytes = 0;   // acked: chunks; bytes: what they were
  #sent = []; #base = Infinity; #steady = false; #lowered = 0;

  /** How much to send at once. */
  get chunk() { return Math.min(Math.max(Math.floor(this.window / 8), 16 * KB), 256 * KB); }
  get full() { return this.flight > 0 && this.flight + this.chunk > this.window; }

  send(size, now = performance.now()) { this.#sent.push({ at: now, size }); this.flight += size; }

  /** The other side has the first n chunks. */
  ack(n, now = performance.now()) {
    for (; this.acked < n && this.#sent.length; this.acked++) {
      const c = this.#sent.shift(), took = now - c.at;
      this.flight -= c.size; this.bytes += c.size;
      this.#base = Math.min(this.#base, took);
      if (took > this.#base + QUEUE) {
        this.#steady = true;
        if (c.at > this.#lowered) {
          if (this.window === MIN) this.#base = took;                   // so little can't be what takes long: the way itself has become longer
          this.#lowered = now; this.window = Math.max(this.window * 0.7, MIN);   // what was sent before the last step down says nothing about it
        }
      } else this.window = Math.min(this.window + (this.#steady ? c.size * MIN / this.window : c.size), MAX);
    }
  }
}
