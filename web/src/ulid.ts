const CROCKFORD = "0123456789ABCDEFGHJKMNPQRSTVWXYZ";

export function newULID(): string {
  const now = Date.now();
  let timeChars = "";
  let t = now;
  for (let i = 9; i >= 0; i--) {
    timeChars = CROCKFORD[t % 32] + timeChars;
    t = Math.floor(t / 32);
  }
  const bytes = new Uint8Array(10);
  crypto.getRandomValues(bytes);
  let randChars = "";
  let bitBuf = 0;
  let bitLen = 0;
  for (const b of bytes) {
    bitBuf = (bitBuf << 8) | b;
    bitLen += 8;
    while (bitLen >= 5) {
      bitLen -= 5;
      randChars += CROCKFORD[(bitBuf >> bitLen) & 31];
    }
  }
  return timeChars + randChars.slice(0, 16);
}
