import { useEffect, useLayoutEffect, useRef, useState, type ReactElement } from 'react';
import { Button, LinkButton } from '@helms-ai/ui';
import { StoryScene } from './StoryScene';
import { conversation, type Story } from './story';
import { product } from './content';
import './story.css';

interface HeroProps {
  readonly tag: string;
}

type Phase = 'story' | 'loading' | 'playing' | 'complete' | 'failed';
type Cue = 0 | 1 | 2 | 3;

// The films share a three-second introduction and two timed replies.
function captionAt(seconds: number): Cue {
  if (seconds < 11.55) return 0;
  if (seconds < 16.5) return 1;
  return seconds < 20.62 ? 2 : 3;
}

interface CaptionProps {
  readonly story: Story;
  readonly cue: Cue;
}

function DemoCaption({ story, cue }: CaptionProps): ReactElement {
  return (
    <div className="demo-caption" aria-hidden="true">
      {story.dialogue.map((line, index) => (
        <span key={line} data-current={cue === index}>
          <strong>{index % 2 === 0 ? 'You' : product.harness}</strong>
          {line}
        </span>
      ))}
    </div>
  );
}

export function StoryHero({ tag }: HeroProps): ReactElement {
  const [phase, setPhase] = useState<Phase>('story');
  const [cue, setCue] = useState<Cue>(0);
  const movie = useRef<HTMLVideoElement>(null);
  const watch = useRef<HTMLButtonElement>(null);
  const panel = useRef<HTMLDivElement>(null);
  const request = useRef(0);
  const showing = phase === 'playing' || phase === 'complete';

  async function start(): Promise<void> {
    const film = movie.current!;
    const attempt = ++request.current;
    if (!film.src || film.error) film.src = '/identity/console/' + conversation.key + '.mp4';
    film.currentTime = 0;
    setCue(0);
    setPhase(showing ? 'playing' : 'loading');
    try {
      await film.play();
      if (attempt === request.current) setPhase('playing');
    } catch {
      if (attempt === request.current) setPhase('failed');
    }
  }

  function exit(): void {
    request.current++;
    movie.current!.pause();
    setPhase('story');
  }

  useEffect(() => {
    const film = movie.current!;
    return () => {
      request.current++;
      if (film.src) film.pause();
    };
  }, []);

  const prior = useRef<Phase>('story');
  useLayoutEffect(() => {
    if (phase === 'playing') panel.current!.focus({ preventScroll: true });
    if ((phase === 'story' && prior.current !== 'story') || phase === 'failed') {
      watch.current!.focus({ preventScroll: true });
    }
    prior.current = phase;
  }, [phase]);

  useEffect(() => {
    if (!showing && phase !== 'loading') return;
    const key = (event: KeyboardEvent): void => {
      if (event.key === 'Escape') exit();
    };
    window.addEventListener('keydown', key);
    return () => window.removeEventListener('keydown', key);
  }, [phase, showing]);

  function progress(seconds: number): void {
    setCue(captionAt(seconds));
    // The last answer finishes typing at 21.84 seconds. Hold its frame for review.
    if (phase === 'playing' && seconds >= 22) setPhase('complete');
  }

  return (
    <div className="product-story" data-scene={conversation.key} data-demo={showing}>
      <StoryScene story={conversation} demoVisible={showing}>
        <div className="copy">
          <div className="brand">
            {product.logo && <img src={product.logo} width="77" height="62" alt="" />}
            <span>{product.name}</span> {tag && <small>{tag}</small>}
          </div>
          <h1>
            {product.headline[0]}{" "}
            <br />
            <em>{product.headline[1]}</em>
          </h1>
          <p>{product.intro}</p>
          <div className="actions">
            <LinkButton href={product.primary.href} variant="primary" tone="brand" size="lg">
              {product.primary.label} <span aria-hidden="true">↓</span>
            </LinkButton>
            <Button size="lg" ref={watch} busy={phase === 'loading'} onClick={() => void start()}>
              <svg aria-hidden="true" width="14" height="14" viewBox="0 0 16 16">
                <path
                  fill="currentColor"
                  d="M3 1.7a.7.7 0 0 1 1-.6l10 6.3a.7.7 0 0 1 0 1.2L4 14.9a.7.7 0 0 1-1-.6Z"
                />
              </svg>
              Watch demo
            </Button>
            <a href={product.secondary.href}>
              {product.secondary.label} <span aria-hidden="true">↗</span>
            </a>
          </div>
          {phase === 'failed' && <p role="status">The demo couldn’t load. Select Watch demo to try again.</p>}
        </div>
      </StoryScene>
      <div
        className="product-demo"
        ref={panel}
        role="region"
        aria-label={product.name + " demo"}
        inert={!showing}
        tabIndex={-1}
      >
        <div className="demo-film">
          <video
            ref={movie}
            width={1920}
            height={1080}
            muted
            playsInline
            preload="none"
            disablePictureInPicture
            aria-hidden="true"
            onTimeUpdate={(event) => progress(event.currentTarget.currentTime)}
            onEnded={() => progress(24)}
            onError={() => setPhase('failed')}
          />
          <span className="sr">
            {conversation.dialogue.join(" ")}
          </span>
          <DemoCaption story={conversation} cue={cue} />
        </div>
        <div className="demo-actions">
          {phase === 'complete' && (
            <>
              <Button onClick={exit} variant="primary" tone="brand" size="lg">
                Exit Demo
              </Button>
              <Button onClick={() => void start()} size="lg">
                Replay Demo
              </Button>
            </>
          )}
        </div>
      </div>
    </div>
  );
}
