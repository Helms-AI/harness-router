import type { Story } from './story';

export const product = {
  "name": "Harness Router",
  "logo": "/identity/logo.svg",
  "harness": "Codex",
  "headline": [
    "Choose a model",
    "for each workspace."
  ],
  "intro": "Keep a request in your current session, send a focused task to another model or compare answers from multiple coding agents.",
  "primary": {
    "label": "Install",
    "href": "#install"
  },
  "secondary": {
    "label": "Read docs",
    "href": "/docs"
  }
} as const;

export const stories = [
  {
    "key": "a",
    "index": 0,
    "title": "Two punches",
    "summary": "Codex and Gemini Neon review one checkout diff.",
    "cues": [
      {
        "at": 0,
        "speaker": "Claude",
        "text": "Can two tools review my checkout diff?"
      },
      {
        "at": 2,
        "speaker": "Router",
        "text": "One request. Two read-only turns."
      },
      {
        "at": 6.5,
        "speaker": "Codex",
        "text": "The save handler has no test."
      },
      {
        "at": 8.1,
        "speaker": "Gemini Neon",
        "text": "Add a test for an empty cart ID."
      },
      {
        "at": 11,
        "speaker": "Claude",
        "text": "Two reports. Who refilled the punch?"
      }
    ],
    "dialogue": [
      "Can Codex review the checkout diff without changing files?",
      "Codex found no test for the cart’s save handler.",
      "Can Gemini Neon check that same diff independently?",
      "Gemini Neon suggests a test with an empty cart ID. Both reviews were read-only."
    ]
  },
  {
    "key": "b",
    "index": 1,
    "title": "The decision dial",
    "summary": "Codex routes a release note to a local writing model.",
    "cues": [
      {
        "at": 0,
        "speaker": "Dev",
        "text": "I’ve got a file edit and a release note."
      },
      {
        "at": 2,
        "speaker": "Router",
        "text": "Codex keeps the file edit."
      },
      {
        "at": 5.9,
        "speaker": "Dev",
        "text": "Shorten the Friday release note locally."
      },
      {
        "at": 7.7,
        "speaker": "Router",
        "text": "Rewrite rule matched. Model confirmed."
      },
      {
        "at": 10.4,
        "speaker": "Local model",
        "text": "Download the release Friday."
      }
    ],
    "dialogue": [
      "Can the release note be shortened on this machine?",
      "Yes. The rewrite rule matches a local model. Shall I use it?",
      "Yes, please shorten it locally.",
      "Download the release Friday."
    ]
  },
  {
    "key": "c",
    "index": 2,
    "title": "Twin launches",
    "summary": "Two worktrees keep mobile navigation fixes separate.",
    "cues": [
      {
        "at": 0,
        "speaker": "Dev",
        "text": "Try two fixes for the mobile navigation."
      },
      {
        "at": 2,
        "speaker": "Router",
        "text": "Launching two isolated worktrees."
      },
      {
        "at": 5,
        "speaker": "Codex",
        "text": "I let the navigation wrap in Nav.css."
      },
      {
        "at": 7.5,
        "speaker": "Claude",
        "text": "I added sideways scrolling in Menu.css."
      },
      {
        "at": 10,
        "speaker": "Dev",
        "text": "Both diffs are ready for review."
      }
    ],
    "dialogue": [
      "Can Codex and Claude fix mobile navigation in separate worktrees?",
      "Both fixes are ready in separate worktrees. Your checkout is unchanged.",
      "Can you show me how the two changes differ?",
      "Codex lets the links wrap. Claude makes the menu scroll sideways."
    ]
  }
] as const satisfies readonly [Story, Story, Story];
