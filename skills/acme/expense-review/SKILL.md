---
name: expense-review
description: Check one or more expenses against the expense and travel policies before someone submits them, and say what is fine, what needs a receipt or approval, and what will be rejected. Use when someone pastes expenses, a receipt summary or a trip budget.
---

# Reviewing expenses

Read `expense-policy.md` and, for trips, `travel-policy.md` from the handbook first. The limits there are the only limits you apply.

## Steps

1. List each expense with its date, category, amount and currency. If the category is unclear, pick the closest policy category and say so.
2. Check each one against the policy: per-day or per-person limits, receipt rules (itemized receipt above $25), approval thresholds ($1,000 manager plus Finance, $5,000 approve before spending), the 30-day submission window, and what is never reimbursed (for example alcohol).
3. Total the trip or report.

## Output

A table with one row per expense:

| Date | What | Amount | Verdict | Why |
|---|---|---|---|---|

Verdict is one of **OK**, **Needs receipt**, **Needs approval**, **Over limit** (say by how much) or **Not reimbursable**.

Under the table, one line with the total that will be reimbursed, and one line with the next step (submit, attach receipts, ask the manager first).

## Rules

- Do not change amounts or convert currencies unless the person gives a rate; flag foreign-currency rows instead.
- If something looks like personal spending, say the policy plainly; do not accuse.
- Cite the policy page at the end.
