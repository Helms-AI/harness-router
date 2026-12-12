import type { CommandExampleProps, CommandStep, SiteNavLink } from '@helms-ai/ui';

export interface HarnessInstall {
  examples?: readonly CommandExampleProps[];
  id: string;
  label: string;
  command: string;
  harnessPrompt: string;
  note?: string;
}

export interface PluginCapability {
  examples?: readonly CommandExampleProps[];
  kind: string;
  name: string;
  summary: string;
}

export interface QuickstartStep {
  steps?: readonly CommandStep[];
  title: string;
  command: string;
  harnessPrompt: string;
}

export interface ReleaseNote {
  examples?: readonly CommandExampleProps[];
  version: string;
  date: string;
  summary: string;
}

export type GuideNavigation = SiteNavLink;

export interface GuideConfig {
  navigation: readonly GuideNavigation[];
}

export interface PluginSiteConfig {
  examples?: readonly CommandExampleProps[];
  guide?: GuideConfig;
  name: string;
  displayName: string;
  version: string;
  headline: string;
  summary: string;
  marketplace: string;
  marketplaceAlias: string;
  repository: string;
  license: string;
  customDomain?: string;
  harnesses: HarnessInstall[];
  capabilities: PluginCapability[];
  quickstart: QuickstartStep[];
  releases: ReleaseNote[];
}

export interface PluginVersionMeta {
  name: string;
  version: string;
  tag: string;
  commit: string;
  builtAt: string;
  marketplace: string;
  source: string;
}
