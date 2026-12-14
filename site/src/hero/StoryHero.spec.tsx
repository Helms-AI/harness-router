import { StrictMode, type ReactElement } from 'react';
import { act, cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { StoryHero } from './StoryHero';
import { product } from './content';
import { conversation } from './story';

function home(): ReactElement {
  return (
    <StrictMode>
      <StoryHero tag="v1.2.3" />
    </StrictMode>
  );
}

const button = (name: string): HTMLElement => screen.getByRole('button', { name });
const current = (): string | null =>
  document.querySelector('.demo-caption [data-current="true"]')!.textContent;
function seek(film: HTMLVideoElement, currentTime: number): void {
  fireEvent.timeUpdate(film, { target: { currentTime } });
}

describe('the full-width product story', () => {
  beforeEach(() => {
    vi.spyOn(HTMLMediaElement.prototype, 'play').mockResolvedValue(undefined);
    vi.spyOn(HTMLMediaElement.prototype, 'pause').mockImplementation(() => {});
  });
  afterEach(() => {
    cleanup();
    vi.restoreAllMocks();
  });


  it('keeps the moving scene behind the chosen film and holds the final answer for replay or exit', async () => {
    const { container, unmount } = render(home());
    const world = container.querySelector('.screen');
    const watch = button('Watch demo');
    const film = container.querySelector('video')!;
    const demo = container.querySelector('.product-demo');
    expect(world).toBeInTheDocument();
    expect(container.querySelectorAll('.product-story')).toHaveLength(1);
    expect(screen.getByRole('link', { name: product.primary.label })).toHaveAttribute('href', product.primary.href);
    expect(screen.getByRole('link', { name: product.secondary.label })).toHaveAttribute('href', product.secondary.href);
    expect(film).not.toHaveAttribute('src');
    expect(film.controls || film.autoplay || film.loop).toBe(false);
    expect(film.muted && film.playsInline).toBe(true);
    expect(film.play).not.toHaveBeenCalled();
    expect(demo).toHaveAttribute('inert');
    await act(async () => {
      fireEvent.click(watch);
    });
    expect(film.play).toHaveBeenCalledOnce();
    const src = '/identity/console/' + conversation.key + '.mp4';
    expect(film).toHaveAttribute('src', src);
    expect(demo).toHaveFocus();
    expect(demo).not.toHaveAttribute('inert');
    fireEvent.keyDown(window, { key: 'Enter' });
    for (const [time, index] of [
      [0, 0],
      [11.55, 1],
      [16.5, 2],
      [20.62, 3],
      [21.99, 3],
    ] as const) {
      seek(film, time);
      expect(current()).toContain(conversation.dialogue[index]);
      expect(screen.queryByRole('button', { name: 'Exit Demo' })).toBeNull();
      expect(screen.queryByRole('button', { name: 'Replay Demo' })).toBeNull();
    }
    seek(film, 22);
    expect(button('Exit Demo')).toBeVisible();
    fireEvent.ended(film);
    expect(current()).toContain(conversation.dialogue[3]);
    expect(film.play).toHaveBeenCalledOnce();
    await act(async () => {
      fireEvent.click(button('Replay Demo'));
    });
    expect(film.currentTime).toBe(0);
    expect(current()).toContain(conversation.dialogue[0]);
    expect(film).toHaveAttribute('src', src);
    expect(film.play).toHaveBeenCalledTimes(2);
    expect(screen.queryByRole('button', { name: 'Exit Demo' })).toBeNull();
    fireEvent.ended(film);
    fireEvent.click(button('Exit Demo'));
    expect(film.pause).toHaveBeenCalledOnce();
    expect(watch).toHaveFocus();
    expect(demo).toHaveAttribute('inert');
    expect(container.querySelector('.screen')).toBe(world);
    unmount();
    expect(film.pause).toHaveBeenCalledTimes(2);
  });

  it('lets Escape return to the same story before the final answer', async () => {
    const { container } = render(home());
    const watch = button('Watch demo');
    await act(async () => {
      fireEvent.click(watch);
    });
    fireEvent.keyDown(window, { key: 'Escape' });
    expect(container.querySelector('.product-demo')).toHaveAttribute('inert');
    expect(watch).toHaveFocus();
  });

  it.each(['resolve', 'reject'])(
    'ignores a late play %s after the request was cancelled',
    async (outcome) => {
      let settle!: () => void;
      vi.mocked(HTMLMediaElement.prototype.play).mockImplementationOnce(
        () =>
          new Promise<void>((resolve, reject) => {
            settle = outcome === 'resolve' ? resolve : () => reject(new Error('Cancelled'));
          }),
      );
      const { container } = render(home());
      fireEvent.click(button('Watch demo'));
      expect(button('Watch demo')).toBeDisabled();
      fireEvent.keyDown(window, { key: 'Escape' });
      await act(async () => settle());
      expect(screen.queryByRole('status')).toBeNull();
      expect(container.querySelector('.product-demo')).toHaveAttribute('inert');
      expect(button('Watch demo')).toBeEnabled();
    },
  );

  it('keeps the character scene usable on playback failure and allows a retry', async () => {
    vi.mocked(HTMLMediaElement.prototype.play).mockRejectedValueOnce(new Error('Unavailable'));
    const { container } = render(home());
    const watch = button('Watch demo');
    await act(async () => {
      fireEvent.click(watch);
    });
    expect(screen.getByRole('status')).toHaveTextContent('try again');
    expect(watch).toHaveFocus();
    const film = container.querySelector('video')!;
    Object.defineProperty(film, 'error', { value: { code: 3 }, configurable: true });
    await act(async () => {
      fireEvent.click(watch);
    });
    expect(screen.queryByRole('status')).toBeNull();
    fireEvent.error(film);
    expect(screen.getByRole('status')).toHaveTextContent('try again');
    expect(container.querySelector('.screen')).toBeInTheDocument();
  });

  it('leaves out a version label when the host does not provide one', () => {
    const { container } = render(<StoryHero tag="" />);
    expect(container.querySelector('.brand small')).toBeNull();
    expect(container.querySelector('.brand')).toHaveTextContent(product.name);
    expect(container.querySelector('h1')).toHaveTextContent(product.headline.join(' '));
  });
});
