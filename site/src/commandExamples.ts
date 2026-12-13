import { commandReferences, type CommandCatalog, type CommandPair } from '@helms-ai/ui';
import type { PluginSiteConfig } from './types';
import examples from '../command-examples.json';
import config from '../plugin.site.json';

const catalog: CommandCatalog = examples;
const installs = [...config.harnesses, ...config.quickstart];

export function lookupExample(value: string): CommandPair | undefined {
  const key = value.trim();
  const exact = Object.hasOwn(catalog, key) ? catalog[key] : undefined;
  if (exact) return typeof exact === 'string' ? { harnessPrompt: exact } : exact;
  const match = installs.find((entry) => entry.command.trim() === key);
  if (match) return match;
  // Forge emits these alternatives in new plugins' installation guides.
  const { marketplace, marketplaceAlias, name, displayName } = config;
  if (key === `claude plugin marketplace add ${marketplace}\nclaude plugin install ${name}@${marketplaceAlias}`)
    return { harnessPrompt: `Add ${marketplace} in Claude Code and install ${displayName} from the ${marketplaceAlias} catalog.` };
  if (key === `codex plugin marketplace add https://github.com/${marketplace}\ncodex plugin add ${name}@${marketplaceAlias}`)
    return { harnessPrompt: `Add ${marketplace} in Codex and install ${displayName} from the ${marketplaceAlias} catalog.` };
  return undefined;
}

const site: PluginSiteConfig = config;
export const siteWithExamples: PluginSiteConfig = {
  ...site,
  examples: commandReferences(catalog, site.summary),
  releases: site.releases.map((entry) => ({ ...entry, examples: commandReferences(catalog, entry.summary) })),
  harnesses: site.harnesses.map((target) => ({ ...target, examples: commandReferences(catalog, target.note ?? '') })),
  capabilities: site.capabilities.map((item) => ({
    ...item, examples: commandReferences(catalog, item.name + ' ' + item.summary, item.name),
  })),
};
