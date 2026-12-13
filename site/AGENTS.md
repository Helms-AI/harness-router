# Command examples

Open every user-facing command example on **Ask your harness**. Give readers a specific request they can copy into their harness. Pair it with the exact **CLI** syntax and a verified **MCP** request where supported. Preserve the target, paths, options, dry runs and approval steps. Keep tool-only actions in their host.

Use `CommandExample` from `@helms-ai/ui` on interactive pages. Include installers, quickstarts, inline references, tables and rendered documentation. Supply `harnessPrompt` for each command. For independent operations in a sequence, give each entry in `steps` its own prompt and command. Keep dependent setup and multiline scripts together.

Check each tab with the keyboard and verify that Copy uses only the selected example. Check narrow screens and both themes. Leave source listings, configuration and sample output intact.

Keep the installer and quickstart requests in `plugin.site.json`. For documentation, add the exact source text and matching request to `command-examples.json`. Check grouped commands in context. Run the site’s coverage tests and production build after changes.
