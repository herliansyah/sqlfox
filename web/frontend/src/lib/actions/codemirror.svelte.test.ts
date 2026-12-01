import { describe, expect, it } from 'vitest';
import { codemirror, type CodeMirrorController } from './codemirror';

describe('codemirror CRLF handling', () => {
  it('mounts, updates, and inserts CRLF text without RangeError', () => {
    const host = document.createElement('div');
    document.body.appendChild(host);
    let controller: CodeMirrorController | null = null;

    const action = codemirror(host, {
      id: 'tab-1',
      doc: 'SELECT 1;\r\nSELECT 2;',
      onReady: (c) => { controller = c; },
    });

    expect(controller).not.toBeNull();
    expect(controller!.getDocument()).toBe('SELECT 1;\nSELECT 2;');

    // Update from longer doc (cursor at end) to shorter CRLF doc
    action.update({ id: 'tab-1', doc: 'a\r\nb' });
    expect(controller!.getDocument()).toBe('a\nb');

    // Insert CRLF text at selection
    expect(controller!.insertAtSelection('x\r\ny')).toBe(true);
    expect(controller!.getDocument()).toBe('a\nbx\ny');

    action.destroy();
    host.remove();
  });
});
