import { useLayoutEffect, useState, type ReactElement } from 'react';
import { createPortal } from 'react-dom';
import { StoryHero } from '../hero/StoryHero';
import { product } from '../hero/content';
import '../styles/product-identity.css';

interface Slots {
  readonly story: HTMLElement;
  readonly install: HTMLElement;
}

interface IdentityProps {
  readonly tag: string;
}

// The shared template owns its installer and capabilities. Leave both in place
// while the docs router exchanges the contents of the main landmark.
export function ProductIdentity({ tag }: IdentityProps): ReactElement | null {
  const [slots, setSlots] = useState<Slots | null>(null);
  useLayoutEffect(() => {
    const main = document.getElementById('main-content');
    if (!main) return;
    let active: Slots | undefined;
    function detach(): void {
      active?.story.remove();
      active?.install.remove();
      active = undefined;
    }
    function refresh(): void {
      if (active?.story.isConnected) return;
      detach();
      const heading = document.getElementById('hero-heading');
      const band = heading?.closest('section');
      if (!band) {
        setSlots(null);
        return;
      }
      const story = document.createElement('div');
      story.className = 'product-mount';
      const install = document.createElement('div');
      install.className = 'product-setup';
      band.prepend(story);
      heading!.after(install);
      active = { story, install };
      setSlots(active);
    }
    refresh();
    const observer = new MutationObserver(refresh);
    observer.observe(main, { childList: true });
    return () => {
      observer.disconnect();
      detach();
    };
  }, []);
  useLayoutEffect(() => {
    if (!slots || location.hash !== '#install') return;
    const target = slots.install.querySelector<HTMLElement>('#install')!;
    const frame = requestAnimationFrame(() => {
      target.focus({ preventScroll: true });
      target.scrollIntoView({ behavior: 'instant', block: 'start' });
    });
    return () => cancelAnimationFrame(frame);
  }, [slots]);
  if (!slots) return null;
  return (
    <>
      {createPortal(<StoryHero tag={tag} />, slots.story)}
      {createPortal(
        <>
          <h2 id="install" tabIndex={-1}>Install {product.name}</h2>
          <p>Choose your harness and copy the request to get started.</p>
          <a href="#quickstart">
            Quickstart guide <span aria-hidden="true">↗</span>
          </a>
        </>,
        slots.install,
      )}
    </>
  );
}
