import { stories } from './content';

export interface Cue {
  readonly at: number;
  readonly speaker: string;
  readonly text: string;
}

export interface Story {
  readonly key: 'a' | 'b' | 'c';
  readonly index: 0 | 1 | 2;
  readonly title: string;
  readonly summary: string;
  readonly cues: readonly [Cue, ...Cue[]];
  readonly dialogue: readonly [request: string, response: string, followUp: string, result: string];
}

export function chooseStory(sample: number): Story {
  return stories[sample < 1 / 3 ? 0 : sample < 2 / 3 ? 1 : 2];
}

function initialStory(): Story {
  if (import.meta.env.DEV) {
    const key = new URLSearchParams(window.location.search).get('story');
    const selected = stories.find((story) => story.key === key);
    if (selected) return selected;
  }
  return chooseStory(Math.random());
}

// Draw once per page, including across theme changes and client-side navigation.
export const conversation = initialStory();
