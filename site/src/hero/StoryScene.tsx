import { useEffect, useRef, useState, type ReactElement, type ReactNode } from 'react';
import type { Cue, Story } from './story';

interface Playback {
  dispose(): void;
}

interface Stage {
  readonly layer: HTMLElement;
  readonly anchor: HTMLElement;
  readonly index: Story['index'];
  onTime(seconds: number): void;
  onFallback(): void;
}

interface MotionModule {
  mount(stage: Stage): Promise<Playback>;
}

type MotionLoader = () => Promise<MotionModule>;
const motionURL = '/identity/stories/motion.js';
function loadMotion(): Promise<MotionModule> {
  return import(/* @vite-ignore */ new URL(motionURL, document.baseURI).href);
}

interface SceneProps {
  readonly demoVisible?: boolean;
  readonly story: Story;
  readonly children: ReactNode;
  readonly load?: MotionLoader;
}

function lineAt(cues: Story['cues'], seconds: number): Cue {
  let line = cues[0];
  for (const cue of cues) {
    if (cue.at > seconds) break;
    line = cue;
  }
  return line;
}

/** Keep the scene and its clock mounted while the demonstration is visible. */
export function StoryScene({ story, children, demoVisible, load = loadMotion }: SceneProps): ReactElement {
  const screen = useRef<HTMLDivElement>(null);
  const anchor = useRef<HTMLDivElement>(null);
  const [line, setLine] = useState<Cue>(story.cues[0]);
  const [fallback, setFallback] = useState(false);
  useEffect(() => {
    const layer = screen.current!;
    const target = anchor.current!;
    let alive = true;
    let active: Playback | undefined;
    function failed(): void {
      if (alive) setFallback(true);
    }
    async function begin(): Promise<void> {
      const motion = await load();
      if (!alive) return;
      let previous: Cue | undefined;
      active = await motion.mount({
        layer,
        anchor: target,
        index: story.index,
        onFallback: failed,
        onTime(seconds) {
          if (!alive) return;
          const cue = lineAt(story.cues, seconds);
          if (previous === cue) return;
          previous = cue;
          setLine(cue);
        },
      });
      if (!alive) active.dispose();
    }
    void begin().catch(failed);
    return () => {
      alive = false;
      active?.dispose();
    };
  }, [load, story]);
  return (
    <>
      <div className="screen" ref={screen} aria-hidden="true" />
      <div className="frame" inert={demoVisible}>
        {children}
        <figure className="sequence" aria-label={story.title}>
          <div className="anchor" ref={anchor}>
            <img className="poster" src={'/identity/stories/' + story.key + '.webp'} alt="" />
          </div>
          <figcaption>
            <span className={fallback ? 'fallback' : 'sr'}>{story.summary}</span>
            {!fallback && (
              <div className="dialogue" aria-hidden="true">
                <div className="receipt">{story.title}</div>
                <div className="line">
                  <strong data-voice={line.speaker}>{line.speaker}</strong>
                  <span>{line.text}</span>
                </div>
              </div>
            )}
          </figcaption>
        </figure>
      </div>
    </>
  );
}
