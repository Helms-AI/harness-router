import { StrictMode, type ComponentProps } from 'react';
import { act, cleanup, render, screen } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { StoryScene } from './StoryScene';
import { chooseStory } from './story';
import { stories } from './content';

type Loader = NonNullable<ComponentProps<typeof StoryScene>['load']>;
type Motion = Awaited<ReturnType<Loader>>;
type Playback = Awaited<ReturnType<Motion['mount']>>;

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllEnvs();
  window.history.replaceState(null, '', '/');
});

describe('story selection', () => {
  it('assigns a third of the draw to each related pair', () => {
    for (const index of [0, 1, 2] as const) {
      expect(chooseStory(index / 3)).toEqual(stories[index]);
      expect(chooseStory((index + 1) / 3 - Number.EPSILON)).toEqual(stories[index]);
    }
  });

  it.each(['a', 'b', 'c'])('pins %s in a development preview', async (key) => {
    vi.resetModules();
    vi.stubEnv('DEV', true);
    window.history.replaceState(null, '', '/?story=' + key);
    const draw = vi.spyOn(Math, 'random');
    const { conversation } = await import('./story');
    expect(conversation.key).toBe(key);
    expect(draw).not.toHaveBeenCalled();
  });

  it.each([true, false])('uses one draw across route changes with DEV set to %s', async (dev) => {
    vi.resetModules();
    vi.stubEnv('DEV', dev);
    window.history.replaceState(null, '', dev ? '/?story=unknown' : '/?story=c');
    const draw = vi.spyOn(Math, 'random').mockReturnValue(0.5);
    const { conversation } = await import('./story');
    expect(conversation.key).toBe('b');
    window.history.replaceState(null, '', '/docs');
    expect((await import('./story')).conversation).toBe(conversation);
    expect(draw).toHaveBeenCalledOnce();
  });
});

interface Deferred<T> {
  readonly promise: Promise<T>;
  resolve(value: T): void;
}

function deferred<T>(): Deferred<T> {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>((finish) => { resolve = finish; });
  return { promise, resolve };
}

describe('story playback', () => {
  it.each(stories)('shows the matching dialogue and cycles back to the first cue for $key', async (story) => {
    const dispose = vi.fn();
    const mount = vi.fn<Motion['mount']>().mockResolvedValue({ dispose });
    const { container, unmount } = render(
      <StrictMode>
        <StoryScene story={story} load={async () => ({ mount })}>
          Details
        </StoryScene>
      </StrictMode>,
    );
    await act(async () => {});
    expect(mount).toHaveBeenCalledOnce();
    const stage = mount.mock.calls[0]![0];
    expect(stage.index).toBe(story.index);
    expect(stage.anchor.querySelector('img')).toHaveAttribute('src', '/identity/stories/' + story.key + '.webp');
    expect(stage.layer).toHaveAttribute('aria-hidden', 'true');
    expect(screen.getByRole('figure', { name: story.title })).toContainElement(stage.anchor);
    expect(screen.getByText(story.summary)).toHaveClass('sr');
    for (const cue of [...story.cues, story.cues[0]]) {
      act(() => stage.onTime(cue.at));
      act(() => stage.onTime(cue.at + 0.01));
      expect(container.querySelector('.line span')!.textContent).toBe(cue.text);
      expect(container.querySelector('.line strong')!.textContent).toBe(cue.speaker);
    }
    act(() => stage.onFallback());
    expect(screen.getByText(story.summary)).toHaveClass('fallback');
    expect(container.querySelector('.dialogue')).toBeNull();
    unmount();
    expect(dispose).toHaveBeenCalledOnce();
    stage.onTime(4);
    stage.onFallback();
    expect(container).toBeEmptyDOMElement();
  });

  it('keeps artwork and readable text after a failed import', async () => {
    vi.spyOn(document, 'baseURI', 'get').mockReturnValue('about:blank');
    const story = stories[0];
    render(<StoryScene story={story}>Install</StoryScene>);
    await act(async () => {});
    expect(screen.getByText(story.summary)).toHaveClass('fallback');
    expect(screen.getByRole('figure').querySelector('img')).toHaveAttribute('src', '/identity/stories/a.webp');
  });

  it('ignores a module which finishes loading after navigation', async () => {
    const pending = deferred<Motion>();
    const mount = vi.fn<Motion['mount']>();
    const { unmount } = render(<StoryScene story={stories[1]} load={() => pending.promise}>Install</StoryScene>);
    unmount();
    await act(async () => pending.resolve({ mount }));
    expect(mount).not.toHaveBeenCalled();
  });

  it('disposes a renderer that becomes ready after navigation', async () => {
    const pending = deferred<Playback>();
    const dispose = vi.fn();
    const mount = vi.fn<Motion['mount']>().mockReturnValue(pending.promise);
    const { unmount } = render(<StoryScene story={stories[2]} load={async () => ({ mount })}>Install</StoryScene>);
    await act(async () => {});
    expect(mount).toHaveBeenCalledOnce();
    unmount();
    expect(dispose).not.toHaveBeenCalled();
    await act(async () => pending.resolve({ dispose }));
    expect(dispose).toHaveBeenCalledOnce();
  });
});
