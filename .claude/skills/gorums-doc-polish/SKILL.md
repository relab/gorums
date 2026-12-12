---
name: gorums-doc-polish
description: Review and rewrite Gorums and benchkit documentation in small, editable batches. Use for Go API docs, internal and test comments, generated documentation, and guides.
---

# Gorums Documentation Polish

## Review

* Identify the reader and the question the passage should answer.
  Check behavioral claims against the implementation, tests, and examples.
  Flag discrepancies that need a maintainer decision.
* Review two to five related passages at a time.
  For each, link the source and show **Original** and **Proposed** as plain prose that reads well aloud.
  Use **Remove** for redundant text.
  Explain a non-obvious change in one sentence.
* Keep the original as the baseline.
  When reviewing on an editable Page, reread it before each revision and incorporate the maintainer's edits into the proposal.

## Rewrite

* Lead API docs with what callers can rely on, including relevant limits and causes of errors.
  Explain design reasons and invariants in internal comments, and why a case or assertion matters in tests.
  Start guides with the reader's task.
* Check old-to-new flow sentence by sentence.
  Start from familiar information, explain the new concept, then name it.
  Use that name consistently.
  Keep each paragraph focused on one point.
* Make each API comment understandable on its own.
  Use parallel wording for related operations where their contracts agree.
  Preserve meaningful distinctions and qualifications.

## Apply and Verify

* Apply the latest agreed wording to the source.
  Restore formatting, examples, and links alongside the claims they support.
  Follow repository conventions.
* For generated text, edit the owning template or schema and regenerate.
  Read the result in context and check affected documentation, links, commands, and examples.
