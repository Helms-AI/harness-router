import { act, cleanup, fireEvent, render, screen, within } from '@testing-library/react';
import { compileDocsArtifacts } from '@helms-ai/docs/compiler';
import { afterEach, expect, it } from 'vitest';
import config from '../plugin.site.json';
import { CommandGuide } from '@helms-ai/ui';
import { lookupExample, siteWithExamples } from './commandExamples';
import catalog from '../command-examples.json';

afterEach(() => {
  cleanup();
  document.getElementById('root')?.remove();
});

it('keeps each catalog request distinct from its syntax', () => {
  for (const key of Object.keys(catalog)) {
    const request = lookupExample(key)?.harnessPrompt ?? '';
    expect(request.trim(), key).not.toBe('');
    expect(request.trim(), key).not.toBe(key.trim());
  }
});

it('preserves the full command sequence and gives each selectable step its own request', () => {
  const executable = (source: string): string => source.split('\n')
    .filter((line) => line.trim() && !line.trimStart().startsWith('#')).join('\n');
  for (const key of Object.keys(catalog)) {
    const steps = lookupExample(key)?.steps;
    if (!steps) continue;
    expect(steps.length).toBeGreaterThan(1);
    expect(executable(steps.map((step) => step.command).join('\n'))).toBe(executable(key));
    for (const step of steps) {
      expect(step.harnessPrompt.trim()).not.toBe('');
      expect(step.harnessPrompt.trim()).not.toBe(step.command.trim());
    }
  }
  for (const item of siteWithExamples.quickstart) {
    if (!item.steps) continue;
    expect(item.steps.map((step) => step.command).join(' && ')).toBe(item.command);
    expect(item.steps.every((step) => step.harnessPrompt.trim())).toBe(true);
  }
});

it('pairs all installers, quickstarts and published shell examples with specific requests', async () => {
  for (const item of [...config.harnesses, ...config.quickstart]) {
    expect(item.harnessPrompt.trim().length).toBeGreaterThan(12);
    expect(item.harnessPrompt.trim()).not.toBe(item.command.trim());
  }
  const { conceptPayloads } = await compileDocsArtifacts({ siteDir: process.cwd() });
  const missing: string[] = [];
  for (const entry of conceptPayloads.values()) {
    if (!entry.html.includes('<code') && !entry.html.includes('hd-h')) continue;
    const fragment = document.createElement('template');
    fragment.innerHTML = entry.html;
    for (const target of fragment.content.querySelectorAll<HTMLElement>('td code, .hd-h')) {
      const cell = target.closest('td');
      const header = cell?.closest('table')?.querySelectorAll('thead th')[cell.cellIndex]?.textContent ?? '';
      const value = (target.textContent ?? '').replace(/^#\s*/, '').trim();
      const tool = /^(?:MCP Tool|Tool)$/i.test(header) && /^[a-z][a-z0-9]*_[a-z0-9_]+$/.test(value);
      const syntax = /^CLI (?:Command|Equivalent)/i.test(header) && /^[a-z]/i.test(value);
      const command = /^Command$/i.test(header) && /^(?:node |npm |[a-z][a-z-]+ )/.test(value);
      const heading = target.classList.contains('hd-h') && /^spi_[a-z0-9_]+$/.test(value);
      if ((tool || syntax || command || heading) && !lookupExample(value)?.harnessPrompt.trim())
        missing.push(entry.repoPath + ' — ' + value.slice(0, 56));
    }
    for (const block of fragment.content.querySelectorAll<HTMLElement>('.hd-code-block')) {
      const code = block.querySelector('pre code')?.textContent ?? '';
      if (!/^(?:sh|bash|shell|zsh|console)$/.test(block.dataset.lang ?? '') &&
          !code.startsWith('/plugin ') &&
          !(/^jsonl?$/.test(block.dataset.lang ?? '') && code.includes('"jsonrpc"') && code.includes('"method"'))) continue;
      if (!lookupExample(code)?.harnessPrompt.trim()) missing.push(entry.repoPath + ' — ' + code.slice(0, 56));
    }
  }
  expect(missing).toEqual([]);
}, 20000);

it('enhances lazy documentation once, keeps raw source and restores the original on teardown', async () => {
  const item = config.quickstart[0];
  if (!item) throw new Error('Expected a quickstart');
  const root = document.createElement('main');
  root.id = 'root';
  document.body.append(root);
  const app = render(<CommandGuide lookup={lookupExample} />);
  const article = document.createElement('article');
  article.className = 'hd-prose';
  const block = document.createElement('div');
  block.className = 'hd-code-block';
  const code = document.createElement('code');
  code.textContent = item.command;
  block.append(code);
  article.append(block);
  await act(async () => { root.append(article); });
  const rail = screen.getByRole('tablist');
  expect(within(rail).getByRole('tab', { name: 'Ask your harness' })).toHaveAttribute('aria-selected', 'true');
  expect(screen.getByRole('tabpanel')).toHaveTextContent(item.harnessPrompt.replace(/\s+/g, ' '));
  fireEvent.click(within(rail).getByRole('tab', { name: 'CLI' }));
  expect(screen.getByRole('tabpanel').textContent).toBe(item.command);
  expect(block.hidden).toBe(true);
  const replacement = block.cloneNode(true);
  if (!(replacement instanceof HTMLElement)) throw new Error('Expected a code block');
  replacement.hidden = false;
  await act(async () => { article.replaceChildren(replacement); });
  expect(screen.getAllByRole('tablist')).toHaveLength(1);
  app.unmount();
  expect(article.querySelector('[hidden], .command-slot')).toBeNull();
});
