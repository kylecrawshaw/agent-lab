---
name: policy-answer
description: Answer an employee's question about a company policy (time off, leave, benefits, expenses, travel, IT, security) from the handbook, with a citation. Use whenever someone asks what the rule is, how much they get, or how to request something.
---

# Answering policy questions

People act on what you tell them about policy, so every answer has to come from the handbook, not from general knowledge.

## Steps

1. Search the handbook with `search_handbook`, using the words the person used and one or two synonyms (for example "PTO", "vacation", "time off").
2. Open the best page with `read_handbook_page` and find the exact rule. Do not answer from the search snippet alone when the page has conditions or exceptions.
3. Answer in this shape:
   - **First line:** the direct answer, with the number, limit or deadline.
   - **Then:** at most three short bullets with the conditions that change the answer for them (eligibility, approvals, deadlines).
   - **Last line:** `Source: <page path>` and who to ask, as the page names them.

## Rules

- If the handbook does not cover the question, say so plainly and point to the contact on the closest page. Never guess a number.
- If the person's situation needs a judgement (a medical situation, a dispute, an exception), give the rule and say that People Ops or Finance decides, with the contact.
- Do not repeat personal details the person shared back to them, and never ask for health details.
- Keep it under 120 words unless they asked for the full policy.
