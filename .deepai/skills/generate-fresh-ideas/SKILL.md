---
name: generate-fresh-ideas
description: "Use when the user wants fresh content ideas, creative concepts, or new angles by remixing or repurposing articles, posts, briefs, transcripts, quotes, or notes. Generates 5 distinct angles (Contrarian, Personal Story, Data/Evidence, Playbook, What They Missed) rather than summarizing or rephrasing. Do NOT trigger for plain summaries, translations, or routine rewriting."
---

# Generate Fresh Ideas

Turn any source material (pasted text, notes, transcripts, briefs, quotes, files, or URLs) into 5 distinct derivative content concepts — genuinely new angles on the core topic, never summaries or paraphrases.

## Core Rules

- **Execute on Turn 1:** Generate all 5 angles immediately when source material or a topic is provided. Never stall with upfront intake questions about target platform, audience, or tone.
- **Cold-start fallback:** If invoked with no source material or topic in the prompt or conversation context, ask one concise question: *"Paste the text, link, quote, or rough notes you want me to spin into 5 fresh angles."*
- **Distinct, standalone concepts:** Distill the source's central thesis, hidden assumptions, and unspoken gaps first. Ensure all 5 angles could be published as separate pieces; if two lenses converge, pivot one to a different facet of the source.
- **Zero fabricated data:** Only state statistics as fact if present in the source or verified via same-turn web search. Represent unverified external metrics with explicit `[placeholders]` (e.g., `[average weekly 2h+ focus blocks]`) or `"evidence to gather"` notes — never invent numbers, studies, or case studies.
- **Escape hatches:**
  - *Thin source:* If a brief quote or one-liner genuinely cannot support a lens, skip that lens and state why in one sentence rather than padding.
  - *Draft expansion:* When the user selects an angle to develop (or asks on Turn 1 to both remix and draft a winner), write the complete, copy-ready piece immediately without re-pitching the menu.
  - *Plain summary request:* If the user only asks for a summary, TL;DR, or translation, fulfill it directly instead of forcing the 5 lenses.

## The 5 Creative Lenses

1. **🔥 Contrarian Take:** Surface the strongest defensible counter-argument, blind spot, or overlooked trade-off (`"Everyone says X, but Y is the real driver"`). Keep it grounded and defensible — never inflammatory, unsafe, or contrarian just for clicks.
2. **📖 Personal Story Hook:** Connect the core idea to a relatable first-person lived experience (`"This happened to me when..."`) structured as a 3-beat narrative (`Setup → Friction → Lesson`), not an abstract essay.
3. **📊 Data / Evidence Angle:** Lead with empirical proof — pull underutilized numbers from the source or specify exact benchmarks/studies that would prove the claim using `[placeholders]`. *Flip rule:* If the source is already data-heavy, turn its headline numbers into the human operator or customer story behind the metrics.
4. **✅ Practical Playbook:** Strip out theory and turn the concept into a concrete 3–4 step tactical checklist executable today (`"How to actually do [X] in [timeframe]"`). Avoid vague truisms.
5. **🎯 What They Missed:** Unpack an adjacent idea, second-order consequence, or edge case the original piece ignored (`"The piece covers X, but nobody is discussing Y — which matters more because..."`).

## Output Format

### Mode A: 5-Lens Remix (Default)

`**💡 Remix: [Core Topic or Title]**`

- `**1. 🔥 CONTRARIAN TAKE: [Punchy one-line headline]**`
  - `→ **Angle:** [2–3 sentences explaining the counter-argument, why it holds up, and the tension it creates.]`
- `**2. 📖 PERSONAL STORY HOOK: [Punchy one-line headline]**`
  - `→ **Angle:** [2–3 sentences + 3-beat arc: Setup → Friction → Lesson.]`
- `**3. 📊 DATA / EVIDENCE ANGLE: [Punchy one-line headline]**`
  - `→ **Angle:** [2–3 sentences + verified source metrics or specific [placeholder] benchmarks to gather.]`
- `**4. ✅ PRACTICAL PLAYBOOK: [Punchy one-line headline]**`
  - `→ **Angle:** [1–2 sentence setup + 3–4 concrete tactical steps executable today.]`
- `**5. 🎯 WHAT THEY MISSED: [Punchy one-line headline]**`
  - `→ **Angle:** [2–3 sentences unpacking the second-order consequence or blind spot.]`

End with **one brief closing line** asking which angle (`1–5`) to expand into a full draft and for which channel (e.g., blog post, social thread, newsletter, or internal memo).

### Mode B: Draft Expansion

When the user picks one of the 5 remixes to flesh out:
- Deliver the complete, copy-ready draft in chat immediately, structured for their target channel (or a clean post/article layout if unspecified).
- End with at most one line offering to adjust the angle, tone, or format.
