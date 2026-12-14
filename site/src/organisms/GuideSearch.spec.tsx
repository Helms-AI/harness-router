import { act, fireEvent, render, screen } from '@testing-library/react';
import { afterAll, afterEach, beforeAll, describe, expect, it, vi, type Mock } from 'vitest';
import type { DocsSearchIndexData, DocsVirtualModule } from '@helms-ai/docs';
import docsBundle from 'virtual:plugin-docs';
import { GuideSearch, type GuideSearchProps, type SearchEntry } from './GuideSearch';

const seed = docsBundle.manifest.concepts[0];
if (!seed) throw new Error('Guide search requires a documentation concept');

const concept = { ...seed, key: 'messages/web hooks', title: 'Subscriptions', description: 'Watch a channel' };
const index: DocsSearchIndexData = {
  format: 'bm25',
  digest: docsBundle.manifest.digest,
  docs: [[concept.key, 12]],
  terms: { delivery: [0, 2] },
};
const entries: readonly SearchEntry[] = [
  { title: 'Settings', detail: 'Configure rooms', href: '/settings' },
  { title: 'Browse', detail: 'Join a channel', href: '/rooms/list' },
  { title: 'Private rooms', detail: 'Manage invitations', href: '/invite' },
  { title: 'Rooms', detail: 'Team directory', href: '/directory' },
];

interface SearchFixture extends GuideSearchProps {
  navigate: Mock<GuideSearchProps['navigate']>;
  onClose: Mock<GuideSearchProps['onClose']>;
}

function props(searchIndex: DocsSearchIndexData | null = index): SearchFixture {
  const docs: DocsVirtualModule = {
    ...docsBundle,
    manifest: { ...docsBundle.manifest, concepts: [concept], conceptCount: 1 },
    searchIndex,
  };
  return { docs, entries, navigate: vi.fn<GuideSearchProps['navigate']>(), onClose: vi.fn<GuideSearchProps['onClose']>() };
}

function search(value: string): void {
  fireEvent.change(screen.getByRole('textbox'), { target: { value } });
}

// jsdom does not implement the native dialog method used by the shared UI.
const dialog = HTMLDialogElement.prototype;
const nativeShow = Object.getOwnPropertyDescriptor(dialog, 'showModal');
beforeAll(() => {
  if (!nativeShow) {
    Object.defineProperty(dialog, 'showModal', {
      configurable: true,
      value(this: HTMLDialogElement): void { this.open = true; },
    });
  }
});
afterAll(() => {
  if (!nativeShow) Reflect.deleteProperty(dialog, 'showModal');
});
afterEach(() => vi.unstubAllGlobals());

describe('Guide search', () => {
  it('focuses the query and ranks exact, partial, path and description hits ahead of misses', () => {
    const fixture = props();
    render(<GuideSearch {...fixture} />);
    expect(screen.getByRole('dialog', { name: 'Search ' + fixture.docs.manifest.displayName })).toBeVisible();
    expect(screen.getByRole('textbox', { name: 'Search documentation' })).toHaveFocus();
    expect(screen.getByRole('status')).toHaveTextContent('5 results');
    search('  ROOMS  ');
    expect(screen.getAllByRole('link').map(link => link.getAttribute('href')))
      .toEqual(['/directory', '/invite', '/rooms/list', '/settings']);
    expect(screen.getByRole('status')).toHaveTextContent('Selected Rooms');
  });

  it('clamps arrow navigation at both ends, scrolls the selection into view and resets on edit', () => {
    const fixture = props();
    render(<GuideSearch {...fixture} />);
    const input = screen.getByRole('textbox');
    search('channel');
    const first = screen.getByRole('link', { name: /Subscriptions/ });
    const second = screen.getByRole('link', { name: /Browse/ });
    const scroll = vi.fn();
    Object.defineProperty(second, 'scrollIntoView', { value: scroll });
    expect(fireEvent.keyDown(input, { key: 'ArrowUp' })).toBe(false);
    expect(first).toHaveAttribute('aria-current', 'true');
    fireEvent.keyDown(input, { key: 'ArrowDown' });
    fireEvent.keyDown(input, { key: 'ArrowDown' });
    expect(scroll).toHaveBeenCalledWith({ block: 'nearest' });
    expect(first).not.toHaveAttribute('aria-current');
    expect(second).toHaveAttribute('aria-current', 'true');
    search('delivery');
    expect(screen.getByRole('status')).toHaveTextContent(/^1 result(?!s)/);
    expect(screen.getByRole('link')).toHaveAttribute('aria-current', 'true');
    fireEvent.keyDown(input, { key: 'Enter' });
    expect(fixture.onClose).toHaveBeenCalledBefore(fixture.navigate);
    expect(fixture.navigate).toHaveBeenCalledWith('/docs/messages/web%20hooks');
  });

  it('does nothing on empty submission and cancels on Escape', () => {
    const fixture = props();
    render(<GuideSearch {...fixture} />);
    search('no-such-page');
    expect(screen.getByRole('status')).toHaveTextContent('No results. Try another term.');
    const input = screen.getByRole('textbox');
    fireEvent.keyDown(input, { key: 'ArrowDown' });
    fireEvent.keyDown(input, { key: 'Enter' });
    expect(fixture.onClose).not.toHaveBeenCalled();
    fireEvent.keyDown(input, { key: 'Escape' });
    expect(fixture.onClose).toHaveBeenCalledTimes(1);
    expect(fixture.navigate).not.toHaveBeenCalled();
  });

  it('preserves native modifier clicks and routes an ordinary click after closing', () => {
    const fixture = props();
    render(<GuideSearch {...fixture} />);
    const link = screen.getByRole('link', { name: /Browse/ });
    for (const key of ['ctrlKey', 'metaKey', 'altKey', 'shiftKey']) {
      // Observe cancellation after React handles the click, then prevent jsdom navigation.
      const native = vi.fn((event: MouseEvent) => {
        const handled = event.defaultPrevented;
        event.preventDefault();
        return handled;
      });
      document.addEventListener('click', native, { once: true });
      fireEvent.click(link, { [key]: true });
      expect(native).toHaveReturnedWith(false);
    }
    expect(fixture.navigate).not.toHaveBeenCalled();
    expect(fixture.onClose).not.toHaveBeenCalled();
    expect(fireEvent.click(link)).toBe(false);
    expect(fixture.onClose).toHaveBeenCalledBefore(fixture.navigate);
    expect(fixture.navigate).toHaveBeenCalledWith('/rooms/list');
  });

  it('skips loading when there are no concepts and still searches guide links', () => {
    const request = vi.fn<typeof fetch>();
    vi.stubGlobal('fetch', request);
    const fixture = props(null);
    render(<GuideSearch {...fixture} docs={{
      ...fixture.docs, manifest: { ...fixture.docs.manifest, conceptCount: 0, concepts: [] },
    }} />);
    search('rooms');
    expect(screen.getByRole('status')).toHaveTextContent('4 results');
    expect(request).not.toHaveBeenCalled();
  });

  it('loads a separate index, then discards its full-text results when the manifest changes', async () => {
    const request = vi.fn<typeof fetch>().mockResolvedValueOnce(Response.json(index))
      .mockResolvedValueOnce(new Response(null, { status: 404 }));
    vi.stubGlobal('fetch', request);
    const fixture = props(null);
    const { rerender } = render(<GuideSearch {...fixture} />);
    search('delivery');
    expect(await screen.findByRole('link')).toHaveAttribute('href', '/docs/messages/web%20hooks');
    expect(request).toHaveBeenCalledWith('/docs-index.json', { signal: expect.any(AbortSignal) });
    await act(async () => {
      rerender(<GuideSearch {...fixture} docs={{
        ...fixture.docs, manifest: { ...fixture.docs.manifest, digest: 'updated' },
      }} />);
    });
    expect(request).toHaveBeenCalledTimes(2);
    expect(screen.queryByRole('link')).toBeNull();
    search('subscriptions');
    expect(screen.getByRole('link')).toHaveTextContent('Subscriptions');
  });

  it('cancels an in-flight index request on unmount', () => {
    const request = vi.fn<typeof fetch>().mockImplementation((_url, options) =>
      new Promise<Response>((_resolve, reject) => {
        options?.signal?.addEventListener('abort', () => reject(new DOMException('Cancelled', 'AbortError')));
      }),
    );
    vi.stubGlobal('fetch', request);
    const { unmount } = render(<GuideSearch {...props(null)} />);
    const signal = request.mock.calls[0]?.[1]?.signal;
    expect(signal?.aborted).toBe(false);
    unmount();
    expect(signal?.aborted).toBe(true);
  });

  it.each([
    ['offline', () => Promise.reject(new Error('offline'))],
    ['invalid JSON', () => Promise.resolve(new Response('{'))],
    ['null payload', () => Promise.resolve(Response.json(null))],
    ['stale digest', () => Promise.resolve(Response.json({ ...index, digest: 'stale' }))],
    ['invalid length', () => Promise.resolve(Response.json({ ...index, docs: [[concept.key, null]] }))],
    ['incomplete posting', () => Promise.resolve(Response.json({ ...index, terms: { delivery: [0] } }))],
    ['invalid posting', () => Promise.resolve(Response.json({ ...index, terms: { delivery: [0, '2'] } }))],
  ] as const)('keeps local search usable when the index fails (%s)', async (_reason, respond) => {
    const request = vi.fn<typeof fetch>().mockImplementation(respond);
    vi.stubGlobal('fetch', request);
    await act(async () => { render(<GuideSearch {...props(null)} />); });
    expect(request).toHaveBeenCalledOnce();
    search('delivery');
    expect(screen.queryByRole('link')).toBeNull();
    search('subscriptions');
    expect(screen.getByRole('link')).toHaveTextContent('Watch a channel');
  });
});
