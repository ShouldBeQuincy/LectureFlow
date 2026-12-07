Scripts for the fake CLI (fake_test.go lists the directives).

Every script here is constructed from the documentation, not a real
recording (依据文档构造，非真实录制): the event shapes follow the real samples
in ../real (Claude Code 2.1.328 / 2.1.330), and the messages follow the
official error reference (https://code.claude.com/docs/en/errors.md) or the
Agent SDK documentation, as noted at the top of each script. They cover what
the real PoC could not trigger: plan limits, an expired sign-in, refusals,
truncation, an agent that uses tools, crashes and broken output.
