import { describe, it, expect, beforeEach, afterEach } from 'vitest';
import { render, fireEvent, cleanup } from '@testing-library/svelte';
import VirtualGrid from './VirtualGrid.svelte';
import { appState } from '../../stores/appState.svelte';

if (typeof globalThis.ResizeObserver === 'undefined') {
  globalThis.ResizeObserver = class {
    observe() {}
    unobserve() {}
    disconnect() {}
  } as unknown as typeof ResizeObserver;
}

describe('VirtualGrid inline cell edit reactivity', () => {
  beforeEach(() => {
    appState.stagedEdits = {};
    appState.gridEditMode = 'staged';
    appState.isReadOnly = false;
    appState.activeSessionId = 'sess-1';
    appState.currentDatabase = 'app';
    appState.activeConnection = {
      id: 'conn-1',
      name: 'Test',
      driver: 'mysql',
      database_name: 'app',
      environment: 'Development',
    } as any;
    appState.tabs = [
      {
        id: 'tab-inline-edit',
        title: 'table_a',
        sql: 'SELECT * FROM table_a',
        isTableViewer: true,
        tableName: 'table_a',
        database: 'app',
        hiddenColumns: [],
        activeResult: {
          columns: [
            { name: 'id', type: 'int', is_primary_key: true, is_nullable: false },
            { name: 'amount', type: 'int', is_primary_key: false, is_nullable: false },
          ],
          rows: [[1, 1000]],
          duration_ms: 1,
          row_count: 1,
        },
      },
    ];
    appState.activeTabId = 'tab-inline-edit';
  });

  afterEach(() => {
    cleanup();
  });

  it('keeps the edited value visible in the cell label after blur and reverts on discard', async () => {
    const { container } = render(VirtualGrid);

    const cells = container.querySelectorAll('td[role="gridcell"]');
    expect(cells.length).toBeGreaterThanOrEqual(2);
    const amountCell = cells[1] as HTMLTableCellElement;
    expect(amountCell.textContent?.trim()).toBe('1000');

    await fireEvent.dblClick(amountCell);
    const input = container.querySelector('#grid-inline-editor') as HTMLInputElement;
    expect(input).toBeTruthy();

    await fireEvent.input(input, { target: { value: '1' } });
    await fireEvent.blur(input);

    // Editor closes and cell label must display '1', not revert to '1000'
    expect(container.querySelector('#grid-inline-editor')).toBeNull();
    expect(amountCell.textContent?.trim()).toBe('1');
    expect(Object.values(appState.stagedEdits)[0]?.newVal).toBe('1');

    // Discarding staged edits must revert the visible cell label back to '1000'
    appState.discardStagedEdits();
    await Promise.resolve();
    expect(amountCell.textContent?.trim()).toBe('1000');
  });
});
