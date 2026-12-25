---
title: Localization Review Evidence
last_verified: 2026-09-03
status: active
---

# Localization Review Evidence

SpeechKit's shared catalog inventory below records historical normalized hashes.
It is not release evidence. The workspace design standard sections 11.4, 11.8
and 11.9 require automated second-model translation QA and a signed DSSE
attestation binding the exact source, catalogs and checks. Only locales passing
that evidence may be negotiated. Do not infer admission from a row here.

The legacy `localization:evidence` tool maintains these proposal rows for the
existing shared catalogs. A change to a catalog updates its normalized hash and
leaves it as a proposal. The legacy `human-reviewed` state does not substitute
for the current signed automated evidence.

## Catalogs

| locale | catalog | sha256 | review_state | reviewer | reviewed_on | notes |
| --- | --- | --- | --- | --- | --- | --- |
| en | catalogs/en.json | 59171fc47ecbd4386d1f58c0afdd6bd821dd22dac5ef885f11e8d88fdc7dbdfc | proposal | - | - | catalog changed 2026-12-24; re-review required |
| de | catalogs/de.json | 3146c5f23a413d9681c00a0483d21a5da907a17d316d66675d20643413173bc8 | proposal | - | - | catalog changed 2026-12-24; re-review required |
| es | catalogs/es.json | 89497227cce9a7c40d8977cc9076ccfd47991f33e1e00fe52a0ea0f8fb69e9db | proposal | - | - | catalog changed 2026-12-24; re-review required |
| zh-Hans | catalogs/zh-Hans.json | 98ef584b6d27b77d7d0199aefcdefe479372af96fdd82dabbf55d54ad9c468b9 | proposal | - | - | catalog changed 2026-12-24; re-review required |
| hi | catalogs/hi.json | 6b2183c16c1824f758bea437fc67a3e3a8d8a1af84df1b075e17ac8e00f8c2b8 | proposal | - | - | catalog changed 2026-12-24; re-review required |
| ar | catalogs/ar.json | 076d890ba401104a44648d2e3349ff76149e72178172468265662f31e56dfb68 | proposal | - | - | catalog changed 2026-12-24; re-review required |
| fr | catalogs/fr.json | de6bf10dde05ed70b01027529447fe707dd45f5a1252dbb7e1c95afd7dfafdbe | proposal | - | - | prepared candidate, not admitted (not in supportedLocales); signed translation QA outstanding |

## Coverage beyond the catalogs

The catalogs carry the message IDs the framework resolves itself. User-facing
text that still bypasses them is known: the desktop notepad's snapshot status map, the Android
assistant's hardcoded result strings, the desktop activity log, and the
TypeScript voice-ui locales, which should join this evidence file.
