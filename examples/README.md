# Examples

## skills/hello

A minimal `SKILL.md`, kept here as a template instead of under `.agents/skills/`
so that it does not load automatically when you run flyCode from the repository
root.

To try it, copy it into the workspace you are working in:

```bash
mkdir -p .agents/skills
cp -R examples/skills/hello .agents/skills/hello
```

Then start `flycode` from that directory and type `/` — `hello` should appear in
the picker.
