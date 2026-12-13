#!/usr/bin/env node
// Read-only by design. GitHub repository owners control access to deployment credentials.
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { validateDeployConfig } from './validate-deploy-config.mjs';

/** @param {import('./setup-github-deploy.mjs').SetupGithubDeployOptions} options
 *  @returns {import('./setup-github-deploy.mjs').SetupGithubDeployResult} */
export function setupGithubDeploy(options = {}) {
  if (Object.keys(options).some(key => !['siteDir', 'dryRun'].includes(key))) {
    throw new Error('GitHub setup is read-only. Only siteDir and dryRun are supported.');
  }
  const { siteDir, dryRun = false } = options;
  const validation = validateDeployConfig({ siteDir, checkSecrets: !dryRun });
  const repoSlug = validation.repoSlug || null;
  const settingsUrl = repoSlug ? `https://github.com/${repoSlug}/settings/secrets/actions` : null;
  return { ok: validation.ok, mode: 'github', dryRun, repoSlug, settingsUrl, validation };
}

if (process.argv[1] && path.resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  const args = process.argv.slice(2);
  const options = {};
  for (let i = 0; i < args.length; i += 1) {
    if (args[i] === '--site-dir' && args[i + 1]) options.siteDir = args[++i];
    else if (args[i] === '--dry-run') options.dryRun = true;
    else {
      console.error('Usage: npm run setup:github -- [--site-dir PATH] [--dry-run]. This command only checks access.');
      process.exit(2);
    }
  }
  const result = setupGithubDeploy(options);
  process.stdout.write(`${JSON.stringify(result, null, 2)}\n`);
  if (!result.ok) process.exitCode = 1;
}
