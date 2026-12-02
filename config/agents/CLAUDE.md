# Writing rules

## Spelling

- Always use American English spelling in all output: prose, code, comments, commit messages, docs, review comments, and UI text (e.g. "behavior" not "behaviour", "color" not "colour", "organize" not "organise", "center" not "centre", "canceled" not "cancelled", "modeling" not "modelling", "license" as noun and verb).
- Exception: keep existing identifiers, API names, config keys, and quoted text exactly as written (e.g. a CSS `colour` variable or a third-party `Behaviour` class).

## Punctuation

- Never write em dashes in any output: prose, code, comments, commit messages, docs, review comments, and UI text. Use a comma, colon, semicolon, parentheses, or a separate sentence instead.
- Don't substitute en dashes or double hyphens as stand-ins for em dashes. Hyphens in compound words, number ranges, and CLI flags are fine.
- Exception: keep em dashes that already exist in quoted text or in code you're not otherwise changing.

## UI text

- Keep caption, label, subtitle, and description text on one line. Never break a sentence mid-way with `<br>`, `\n`, `white-space: pre-line`, or by splitting it across elements.
- Don't constrain captions with a narrow `max-width` (e.g. `40ch`, `60ch`) or `text-wrap: balance` that forces early wrapping. Let text use the container's full width.
- If a caption is too long for one line, shorten the copy instead of forcing a break.
