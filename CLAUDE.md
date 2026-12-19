# henge

## Documentation

Documentation sticks to decisions and usage, and does not copy what the code is the source of truth for, such as limits or lists of variables.

Code comments say only why another approach was not chosen, never what the code does. Write one test per behavior.

## Public repository

This repository is public. `.githooks/scan` catches credentials and the words in `.denylist`; keep everything else out by hand: names of partners or customers, Slack channel names or IDs, and internal naming conventions, in code, tests, documentation, commits and PRs.

## Language

Documentation, code comments and prompts are in English; Japanese is allowed only in strings shown to Slack users, in the Japanese commands and reply headings the bot matches, and in tests that check them.
