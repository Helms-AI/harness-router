import { StrictMode, type ReactElement } from 'react';
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { product } from '../hero/content';
import { ProductIdentity } from './ProductIdentity';

function page(home: boolean): ReactElement {
  return (
    <StrictMode>
      <main id="main-content">
        {home ? (
          <section aria-labelledby="hero-heading">
            <div>
              <h1 id="hero-heading">Product</h1>
              <input aria-label="Installer" defaultValue="Test" />
            </div>
          </section>
        ) : <article>Documentation</article>}
      </main>
      <ProductIdentity tag="v1.2.3" />
    </StrictMode>
  );
}

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  window.history.replaceState(null, '', '/');
});

describe('Product identity', () => {
  it('waits for a homepage on direct visits to the docs and ignores other updates', async () => {
    const { container, rerender } = render(page(false));
    expect(container.querySelector('.product-story')).toBeNull();
    rerender(page(true));
    const watch = await screen.findByRole('button', { name: 'Watch demo' });
    const extra = document.createElement('aside');
    container.querySelector('main')!.append(extra);
    await waitFor(() => expect(screen.getByRole('button', { name: 'Watch demo' })).toBe(watch));
    expect(container.querySelectorAll('.product-mount')).toHaveLength(1);
    rerender(page(false));
    await waitFor(() => expect(container.querySelector('.product-story')).toBeNull());
    expect(screen.getByRole('article')).toHaveTextContent('Documentation');
  });

  it('ignores layouts without a main landmark', () => {
    const { container } = render(<ProductIdentity tag="v1" />);
    expect(container).toBeEmptyDOMElement();
  });

  it('keeps installer state through the demo and restores one scene after visiting docs', async () => {
    vi.spyOn(HTMLMediaElement.prototype, 'play').mockResolvedValue(undefined);
    vi.spyOn(HTMLMediaElement.prototype, 'pause').mockImplementation(() => {});
    const { rerender, container } = render(page(true));
    const example = screen.getByLabelText('Installer');
    fireEvent.change(example, { target: { value: 'Saved state' } });
    fireEvent.click(screen.getByRole('button', { name: 'Watch demo' }));
    await waitFor(() => expect(container.querySelector('.product-demo')).toHaveFocus());
    fireEvent.keyDown(window, { key: 'Escape' });
    expect(screen.getByLabelText('Installer')).toHaveValue('Saved state');
    rerender(page(false));
    expect(container.querySelector('.product-story')).toBeNull();
    rerender(page(true));
    await waitFor(() => expect(container.querySelectorAll('.product-story')).toHaveLength(1));
    expect(container.querySelectorAll('#install')).toHaveLength(1);
  });

  it('places the installer below the header on a direct fragment link', async () => {
    window.history.replaceState(null, '', '/#install');
    render(page(true));
    const install = screen.getByRole('heading', { name: 'Install ' + product.name });
    const scroll = vi.fn();
    install.scrollIntoView = scroll;
    await waitFor(() => expect(scroll).toHaveBeenCalledWith({ behavior: 'instant', block: 'start' }));
    expect(install).toHaveFocus();
  });
});
