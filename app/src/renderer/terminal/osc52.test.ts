import { describe, expect, it } from 'vitest';
import { osc52Text } from './osc52';

const b64 = (s: string) => Buffer.from(s, 'utf8').toString('base64');

describe('osc52Text', () => {
  it('decodes UTF-8 text for the clipboard, with the empty target tmux sends', () => {
    expect(osc52Text(';' + b64('привет\nmir'))).toBe('привет\nmir');
    expect(osc52Text('c;' + b64('x'))).toBe('x');
  });

  it('ignores a request to read the clipboard, an empty text and broken data', () => {
    for (const bad of ['c;?', ';', 'c', 'c;%%%', 'p;' + b64('primary only')]) expect(osc52Text(bad), bad).toBeNull();
  });
});
