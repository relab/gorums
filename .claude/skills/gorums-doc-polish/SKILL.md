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
* Make each API comment understandable on its own.
  Use parallel wording for related operations where their contracts agree.
  Preserve meaningful distinctions and qualifications.

## Check Each Sentence

Check every sentence of the proposal before you show the proposal.

* **One idea in each sentence.**
  Split a sentence that joins ideas with "and", "so that", "because", or a semicolon.
  Keep most sentences under 20 words.
* **One topic in each paragraph.**
  Name the topic in the first sentence.
  Move a sentence about another topic to a new paragraph.
* **Clear references.**
  For each "it", "its", "that", "this", "they", and "which", name the thing that the word refers to.
  Repeat the noun if the word could refer to something else, or if the reader must look back more than one sentence.
  Keep the word if only one reading is possible.
* **Lists for alternatives.**
  Write three or more options or conditions as a list.
  Start each option with the reader's goal.
* **Useful errors only.**
  Document an error only if the caller can act on the error or would not expect the error.
  Remove an error that the name or signature of the function already implies.
  Remove an error that comes from a mistake in the calling code, if the error message explains the mistake.
* **Purpose of each function.**
  Say when a caller needs the function, if the name does not make the need clear.
* **One place for each explanation.**
  Explain a technique in one doc comment, and link to that comment from other places.
  Repeat a short rule only if the reader must follow the rule to use the declaration.
* **Effect, not process.**
  Say what the reader gets or must do.
  Remove the steps that the code takes to produce the effect.
* **Requirements first.**
  State a requirement with "must" or "must not", and an option with "can".
  Remove the reason unless the reader needs the reason to meet the requirement.

This original has several ideas in each sentence, and "it" refers to the interceptor in one place and to a response in another:

> It must not modify in; to change the request, it passes next a changed copy, as Message shows.
> To observe or modify responses, it passes next its own send function, which receives each response and passes it on to send.
> To reject a request, it returns an error without calling next.

The rewrite gives each goal a list item, and repeats the nouns:

> An interceptor can act on a call in these ways:
>
> * To reject the request, return an error and do not call next.
> * To change the request, pass a modified copy to next.
>   An interceptor must not modify the original request in; see Message.
> * To inspect or change the responses, pass a new send function to next.
>   The new function receives each response, and passes the response or a modified copy to the original send.

## Apply and Verify

* Apply the latest agreed wording to the source.
  Restore formatting, examples, and links alongside the claims they support.
  Follow repository conventions.
* For generated text, edit the owning template or schema and regenerate.
  Read the result in context and check affected documentation, links, commands, and examples.
