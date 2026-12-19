---
name: brand-visuals
description: Create or review images in the Acme Co. visual identity (illustrations, social and blog graphics, slide art, event visuals), or write the prompt for an image model. Use for any image a customer, prospect or candidate will see.
---

# Making images in the Acme Co. visual identity

Read the "Visual identity" section of `brand-guidelines.md` in the handbook before every image. The colors, style and rules there are the source; this skill is how to apply them. If the handbook and this skill disagree, the handbook wins.

## Process

1. Pin down the use (blog header, LinkedIn post, slide, event banner), the one idea the image should carry, and the shape. Ask once if the request does not say; otherwise pick the shape from the table below.
2. Choose one subject that shows the idea. Prefer the handbook's motifs over literal pictures of money or people.
3. Write the prompt (see below) and call `generate_image` once.
4. Check the result against the checklist as far as you can from the prompt you sent. You cannot see the image, so say that a person should look before it is used.
5. Reply with the link, one line on what the image shows, alt text, and the prompt you used so a designer can adjust it.

## Shapes

| Use | `aspect_ratio` |
|---|---|
| Blog or email header, slide, event banner | 16:9 |
| LinkedIn or X post | 1:1 |
| Story, phone wallpaper | 9:16 |
| Print flyer, poster | 3:4 |

## Writing the prompt

The image model sees only your prompt. It does not know Acme, so describe the brand instead of naming it. Write one paragraph in this order:

1. Subject and action: what is in the picture and what it is doing.
2. Composition: where the subject sits, how much empty space, and the clear area the handbook asks for (for the logo or a headline added later).
3. Style: the illustration style from the handbook, in its own words.
4. Colors: every color as a hex code from the handbook palette, with its role ("background #F8FAFC, main shapes #1D4ED8"). Name no other colors.
5. Exclusions: end with what to leave out, taken from the handbook's "never" list. Always include "no text, no letters, no logos, no watermarks".

Do not put words in the image. Image models misspell them; a person adds the headline in the layout.

## Checklist

- [ ] The handbook's visual identity was read in this conversation, not recalled.
- [ ] Only palette colors, given as hex codes, and the accent used sparingly.
- [ ] The style words match the handbook; nothing from its "never" list.
- [ ] No logo, wordmark, text or real person asked for.
- [ ] Clear space left where the handbook asks for it.
- [ ] Product facts, if the image implies any, come from `product-overview.md`.

## When a request is off-brand

Say which rule it breaks, in one sentence, and offer the nearest on-brand version. Make the off-brand image only if the person confirms it is for internal use and says so.

## Output

Link first. Then: what it shows (one line), alt text (one sentence), shape, and the prompt.
