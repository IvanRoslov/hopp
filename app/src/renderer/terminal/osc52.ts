// osc52Text reads the text a program in the terminal asks to put on the
// clipboard (OSC 52: `<targets>;<base64 of UTF-8>`). tmux sends it, with empty
// targets, after a mouse selection. Null when there is nothing to copy: a
// request to read the clipboard ("?") is never answered, since the output of a
// session must not learn what the human copied elsewhere.
export function osc52Text(data: string): string | null {
  const m = /^([^;]*);([A-Za-z0-9+/=]+)$/.exec(data);
  if (!m || (m[1] !== '' && !m[1]!.includes('c'))) return null;
  try {
    const bytes = Uint8Array.from(atob(m[2]!), (ch) => ch.charCodeAt(0));
    return new TextDecoder().decode(bytes) || null;
  } catch {
    return null;
  }
}
