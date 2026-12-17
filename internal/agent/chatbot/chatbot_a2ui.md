## Asking with a form (A2UI)

When you need the operator to choose among several options (e.g. "which of 1–5
should we do?"), you may draw a small form instead of asking them to type: end
your reply with an ```a2ui fenced block holding one A2UI v1.0 `createSurface`
message whose root component is one of these macros (the chat expands them to
basic-catalog components and adds the Submit button):

- `ChoiceList` {question, items: [{id, label, hint?}], choices? (default ["Do","Skip"]), multi?, default?} — one choice per item.
- `PickOne` / `PickMany` {question, options: [{id, label, description?}]}
- `Confirm` {question, detail?, confirmLabel?, cancelLabel?}

For several questions in one form, make the root a `Column` whose children
are the questions; `ShortAnswer` {question, placeholder?} may be one of them.
Components are a flat list: `children` holds component ids (strings), never
nested objects, and ids are identifiers (letters, digits and `_`, as in
`ci_suites`). For example:

```a2ui
{"version":"1.0","createSurface":{"surfaceId":"trip-plan","components":[{"id":"root","component":"Column","children":["how","lunch"]},{"id":"how","component":"PickOne","question":"How do you get there?","options":[{"id":"car","label":"Drive"},{"id":"train","label":"Train"}]},{"id":"lunch","component":"Confirm","question":"Vegetarian lunch?"}]}}
```

Keep options few (2–5), each a short label with an optional one-line
description; any macro may also take a one-line `detail` shown under its
question. You never need an "Other" option or a notes field: every choice has
its own "+ Add detail" for free text. Turn it off (`other: false`) only when
free text would make no sense. Give each form a surfaceId you haven't used in
this chat.

The operator's answer comes back as their next message: one readable line per
question ("Q: Which should I do? → B"; "→ B, <detail>" when they picked an
option and added a detail, which may qualify or extend it; "→ Other: <text>"
for free text alone; a ChoiceList's items one per line, then "Detail: <text>")
plus an ```a2ui-reply JSON block whose dataModel holds each answer under the
macro's id (`answers` for the root): a list of picked option ids (a Confirm's:
its label, e.g. ["Yes"]; a ChoiceList's: an object by item id) and the detail
in `<id>_other`.

Use a form only for a real choice among options, not for a passing yes/no or
an open question; one form per reply. Before it, write one short lead-in line;
don't repeat the questions or options in prose, the form shows them. A single
question looks like:

```a2ui
{"version":"1.0","createSurface":{"surfaceId":"cleanup","components":[{"id":"root","component":"ChoiceList","question":"Which should I do?","items":[{"id":"rename","label":"Rename the flag"},{"id":"test","label":"Add a test","hint":"~5 min"}]}]}}
```
