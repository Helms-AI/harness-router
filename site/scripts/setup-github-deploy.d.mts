import type { ValidateDeployResult } from './validate-deploy-config.mjs';

export interface SetupGithubDeployOptions {
  siteDir?: string;
  dryRun?: boolean;
}

export interface SetupGithubDeployResult {
  ok: boolean;
  mode: 'github';
  dryRun: boolean;
  repoSlug: string | null;
  settingsUrl: string | null;
  validation: ValidateDeployResult;
}

export declare function setupGithubDeploy(options?: SetupGithubDeployOptions): SetupGithubDeployResult;
