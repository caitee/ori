---
name: clawhub
description: Search and install agent skills from ClawHub, the public skill registry.
homepage: https://clawhub.ai
metadata: {"emoji":"🦞"}
---

# ClawHub

Public skill registry for AI agents. Search by natural language (vector search).

## When to use

Use this skill when the user asks any of:
- "find a skill for …"
- "search for skills"
- "install a skill"
- "what skills are available?"
- "update my skills"

## Search

```bash
npx --yes clawhub@latest search "web scraping" --limit 5
```

## Install

Use the current Ori workspace as `<workspace>` in these commands. The default is `~/.ori/workspace`.

```bash
npx --yes clawhub@latest install <slug> --workdir "<workspace>"
```

Replace `<slug>` with the skill name from search results. ClawHub installs it under `<workspace>/skills/`, where Ori discovers it.

## Update

```bash
npx --yes clawhub@latest update --all --workdir "<workspace>"
```

## List installed

```bash
npx --yes clawhub@latest list --workdir "<workspace>"
```

## Notes

- Requires Node.js (`npx` comes with it).
- No API key needed for search and install.
- After install, remind the user to start a new session to load the skill.
