# AI agent token usage

Token usage of AI agent tools on this project, for the course report (git2 issue #90).
One row per member per week. Weeks are the project sprints: W1 starts Monday 26 Oct 2026.

**Recorded through:** 2026-12-08 (Europe/Istanbul). W7 is still open and is recomputed at the next update.

## How the numbers are measured

- Tool: Claude Code. Counted with ccusage 20.1.2, daily report, grouped by week:

  ```sh
  npx ccusage@latest claude daily --project <folder> --since 20261005 --timezone Europe/Istanbul --json --offline
  ```

- Apo's folders: `c--Users-Abdullah-Desktop-Soft-Eng` (the folder that holds the git2 repos) and
  `C--Users-Abdullah-Desktop-BLG-411E---Software-Engineering` (course report work).
- Claude Code deleted logs older than 30 days until 2026-12-08, when retention was set to 365 days.
  Sessions whose log was last written before about 2026-11-08 may be missing. Days not listed in Notes have no log.
  They are not estimated.
- Numbers only. Raw logs are never committed.

## Usage

| Member | Week | Tool | Input | Output | Cache write | Cache read | Total | Source | Notes |
|---|---|---|---:|---:|---:|---:|---:|---|---|
| Apo | W0 (Oct 19–25, before W1) | Claude Code | 288 | 293,894 | 849,911 | 32,152,559 | 33,296,652 | ccusage 20.1.2 | Logs on Oct 21, 22; Opus 5.5 |
| Apo | W1 (Oct 26–Nov 1) | Claude Code | 476 | 485,510 | 1,993,075 | 74,176,843 | 76,655,904 | ccusage 20.1.2 | Logs on Oct 26, 27, 29, 30, 31; Opus 5.5 |
| Apo | W2 (Nov 2–8) | Claude Code | 1,008 | 1,037,025 | 3,345,455 | 125,094,859 | 129,478,347 | ccusage 20.1.2 | Logs on Nov 2–8; Opus 5.5, Haiku 5.5 |
| Apo | W3 (Nov 9–15) | Claude Code | 522 | 335,874 | 1,511,408 | 50,504,149 | 52,351,953 | ccusage 20.1.2 | Logs on Nov 9, 15; Opus 5.5 |
| Apo | W4 (Nov 16–22) | Claude Code | 934 | 732,648 | 2,919,342 | 79,981,516 | 83,634,440 | ccusage 20.1.2 | Logs on Nov 16, 18, 19, 20, 21, 22; Opus 5.5; 21,372,933 of the total from the BLG-411E folder |
| Apo | W5 (Nov 23–29) | Claude Code | 1,104 | 896,996 | 3,262,634 | 206,008,389 | 210,169,123 | ccusage 20.1.2 | Logs on Nov 23, 24, 26, 27, 29; Opus 5.5; 4,512,844 of the total from the BLG-411E folder |
| Apo | W6 (Nov 30–Dec 6) | Claude Code | 1,298 | 689,831 | 2,374,229 | 175,528,363 | 178,593,721 | ccusage 20.1.2 | Logs on Dec 1, 4, 6; Opus 5.5 |
| Apo | W7 (Dec 7–13) | Claude Code | 902 | 303,198 | 1,852,344 | 70,049,810 | 72,206,254 | ccusage 20.1.2 | Open week, through Dec 8; logs on Dec 7, 8; Opus 5.5 |
| **Apo** | **Total** | | **6,532** | **4,774,976** | **18,108,398** | **813,496,488** | **836,386,394** | | Through 2026-12-08 |
