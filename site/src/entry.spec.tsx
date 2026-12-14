import { act, render, screen, within } from '@testing-library/react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, describe, expect, it, vi } from 'vitest';
import type { CommandCatalog } from '@helms-ai/ui';
import commands from '../command-examples.json';
import site from '../plugin.site.json';
import { App } from './App';
import { lookupExample } from './commandExamples';
import type { HarnessInstall, PluginSiteConfig } from './types';

const offset = (): string => document.documentElement.style.getPropertyValue('--site-header-height');

class HeaderObserver implements ResizeObserver {
  static readonly active = new Map<Element, HeaderObserver>();
  private readonly handler: ResizeObserverCallback;

  constructor(handler: ResizeObserverCallback) {
    this.handler = handler;
  }

  observe(element: Element): void {
    HeaderObserver.active.set(element, this);
  }

  unobserve(element: Element): void {
    HeaderObserver.active.delete(element);
  }

  disconnect(): void {
    for (const [element, observer] of HeaderObserver.active) {
      if (observer === this) this.unobserve(element);
    }
  }

  resize(): void {
    this.handler([], this);
  }
}

describe('site entry point', () => {
  let root: Root | undefined;

  async function start(withHeader = true): Promise<void> {
    vi.resetModules();
    const host = document.createElement('div');
    host.id = 'root';
    document.body.append(host);
    // Retain the real root to verify cleanup when the entry point unmounts.
    const mount: typeof createRoot = (node, options) => {
      root = createRoot(node, options);
      return root;
    };
    vi.doMock('react-dom/client', () => ({ createRoot: mount }));
    vi.doMock('./App', () => ({
      App: ({ config }: { config: PluginSiteConfig }) => (
        <>
          {withHeader && <header><nav aria-label="Primary">{config.displayName}</nav></header>}
          <main>{config.headline}</main>
        </>
      ),
    }));
    await act(async () => { await import('./main'); });
  }

  afterEach(() => {
    act(() => root?.unmount());
    root = undefined;
    vi.doUnmock('./App');
    vi.doUnmock('react-dom/client');
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
    HeaderObserver.active.clear();
    document.getElementById('root')?.remove();
    document.documentElement.style.removeProperty('--site-header-height');
  });

  it('mounts the configured site, tracks wrapped navigation and releases the observer', async () => {
    vi.stubGlobal('ResizeObserver', HeaderObserver);
    const height = vi.spyOn(HTMLElement.prototype, 'offsetHeight', 'get').mockReturnValue(76);
    await start();
    const header = screen.getByRole('banner');
    expect(within(header).getByRole('navigation', { name: 'Primary' })).toHaveTextContent(site.displayName);
    expect(screen.getByRole('main')).toHaveTextContent(site.headline);
    expect(offset()).toBe('76px');
    const observer = HeaderObserver.active.get(header);
    expect(observer).toBeDefined();
    height.mockReturnValue(128);
    observer?.resize();
    expect(offset()).toBe('128px');
    act(() => root?.unmount());
    root = undefined;
    expect(HeaderObserver.active.has(header)).toBe(false);
  });

  it('applies the initial heading offset even without a resize observer', async () => {
    vi.stubGlobal('ResizeObserver', undefined);
    vi.spyOn(HTMLElement.prototype, 'offsetHeight', 'get').mockReturnValue(61);
    await start();
    expect(offset()).toBe('61px');
  });

  it('leaves the CSS default alone when the page has no primary navigation', async () => {
    vi.stubGlobal('ResizeObserver', HeaderObserver);
    await start(false);
    expect(screen.getByRole('main')).toBeInTheDocument();
    expect(offset()).toBe('');
    expect(HeaderObserver.active.size).toBe(0);
  });
});


it('uses the local site version when build metadata is unavailable', () => {
  vi.stubGlobal('__PLUGIN_META__', undefined);
  try {
    render(<App />);
    expect(screen.getAllByText('v' + site.version).length).toBeGreaterThan(0);
    expect(screen.getAllByText('dev').length).toBeGreaterThan(0);
  } finally {
    vi.unstubAllGlobals();
  }
});

it('matches complete installer lines and ignores unrelated commands', () => {
  const catalog: CommandCatalog = commands;
  for (const item of [...site.harnesses, ...site.quickstart]) {
    const entry = catalog[item.command.trim()];
    const prompt = typeof entry === 'string' ? entry : entry?.harnessPrompt;
    expect(lookupExample('  ' + item.command + '\n')?.harnessPrompt).toBe(prompt ?? item.harnessPrompt);
  }
  expect(lookupExample('toString')).toBeUndefined();
  expect(lookupExample('codex plugin add unknown')).toBeUndefined();
});

it('handles Forge installation variants and a harness that omits its note', async () => {
  const target: HarnessInstall = {
    id: 'codex', label: 'Codex', command: 'codex plugin add sample@team',
    harnessPrompt: 'Add the Sample plugin from the team catalog.',
  };
  const config: PluginSiteConfig = { ...site, name: 'sample', displayName: 'Sample', marketplaceAlias: 'team', harnesses: [target] };
  vi.resetModules();
  vi.doMock('../plugin.site.json', () => ({ default: config }));
  try {
    const examples = await import('./commandExamples');
    expect(examples.siteWithExamples.harnesses[0]?.examples).toEqual([]);
    expect(examples.lookupExample('claude plugin marketplace add ' + site.marketplace + '\nclaude plugin install sample@team'))
      .toEqual({ harnessPrompt: 'Add ' + site.marketplace + ' in Claude Code and install Sample from the team catalog.' });
    expect(examples.lookupExample('codex plugin marketplace add https://github.com/' + site.marketplace + '\ncodex plugin add sample@team'))
      .toEqual({ harnessPrompt: 'Add ' + site.marketplace + ' in Codex and install Sample from the team catalog.' });
  } finally {
    vi.doUnmock('../plugin.site.json');
    vi.resetModules();
  }
});
