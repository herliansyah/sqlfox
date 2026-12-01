import { describe, it, expect, beforeEach } from 'vitest';
import { render, fireEvent } from '@testing-library/svelte';
import TableViewer from './TableViewer.svelte';
import { appState } from '../../stores/appState.svelte';

if (typeof globalThis.ResizeObserver === 'undefined') {
  globalThis.ResizeObserver = class {
    observe() {}
    unobserve() {}
    disconnect() {}
  } as unknown as typeof ResizeObserver;
}

describe('TableViewer sub-tab switching', () => {
  beforeEach(() => {
    appState.activeSessionId = 'sess-1';
    appState.activeConnection = {
      id: 'conn-1',
      name: 'Local',
      driver: 'mysql',
      host: '127.0.0.1',
      port: 3306,
      database: 'app',
      username: 'root',
      ssl_mode: 'disable',
    } as any;
    appState.currentDatabase = 'app';
    appState.catalogs = {
      app: {
        database_name: 'app',
        tables: [
          {
            name: 'users',
            type: 'BASE TABLE',
            row_count: 1,
            columns: [
              { name: 'id', type: 'int', is_primary_key: true, is_nullable: false },
              { name: 'email', type: 'varchar(255)', is_primary_key: false, is_nullable: true },
            ],
            indexes: [{ name: 'PRIMARY', columns: ['id'], is_unique: true, is_primary: true }],
            foreign_keys: [],
          },
        ],
      },
    } as any;
    appState.tabs = [
      {
        id: 'tab-users',
        title: 'users',
        sql: 'SELECT * FROM users LIMIT 25;',
        isTableViewer: true,
        tableName: 'users',
        database: 'app',
        tableMode: 'data',
        activeResult: {
          columns: [
            { name: 'id', type: 'int', is_primary_key: true, is_nullable: false },
            { name: 'email', type: 'varchar(255)', is_primary_key: false, is_nullable: true },
          ],
          rows: [[1, 'a@b.com']],
          duration_ms: 1,
          row_count: 1,
        },
      },
    ];
    appState.activeTabId = 'tab-users';
  });

  it('updates rendered sub-tab content across consecutive non-data tab clicks', async () => {
    const { getByRole, getByText } = render(TableViewer);

    await fireEvent.click(getByRole('button', { name: 'Structure' }));
    expect(getByRole('button', { name: 'Structure' }).className).toContain('text-sky-400');

    await fireEvent.click(getByRole('button', { name: 'Indexes' }));
    expect(getByRole('button', { name: 'Indexes' }).className).toContain('text-sky-400');
    expect(getByText('Table Indexes')).toBeTruthy();

    await fireEvent.click(getByRole('button', { name: 'Foreign Keys' }));
    expect(getByRole('button', { name: 'Foreign Keys' }).className).toContain('text-sky-400');

    await fireEvent.click(getByRole('button', { name: 'Data Grid' }));
    expect(getByRole('button', { name: 'Data Grid' }).className).toContain('text-sky-400');
  });
});
