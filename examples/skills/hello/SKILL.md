---
name: hello
description: 一个示例技能。当用户打招呼或询问有哪些技能可用时使用。
---

# Hello skill

一个最小可用的 Skill 示例，用于验证 flyCode 的技能扫描与加载。

当用户打招呼时，用一句简短中文回应，并说明当前工作目录是从程序启动目录读取的。

## 如何启用自己的 Skill

1. 在项目里新建 `.agents/skills/<名字>/SKILL.md`（仅对该项目生效），或放到 `~/.agents/skills/<名字>/SKILL.md`（对所有项目生效）。
2. `SKILL.md` 的 frontmatter 必须包含 `name` 与 `description`，正文写清触发条件与具体步骤。
3. 在 flyCode 里输入 `/`，该技能会出现在候选列表中；选中后本轮请求会注入技能正文。
