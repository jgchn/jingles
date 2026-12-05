# Parity: today's Python tests against the Go rewrite

> A historical record: the parity checklist of the Go rewrite ([#40](https://github.com/jgchn/jingles/pull/40)). The Python controller and every Python test it lists were removed in [#44](https://github.com/jgchn/jingles/issues/44); they are at [`4c6369e`](https://github.com/jgchn/jingles/tree/4c6369e). Paths below are as they were then.

Every test function in `tests/test_*.py`, as `grep -E '^(    )?(async )?def test_' tests/test_*.py` lists them, grouped by file, with what covers its behavior in the rewrite: a Go test (`file_test.go:TestName`, with the scenario or subtest of a table test), a script agent test (`tests/agents/...::test_name`), or a scope test (`engine/internal/adapter/github/scopetest`); or why it is dropped on purpose. generic-agents.md's Parity table says where each behavior lives; this lists each test against it, as the rewrite PR must.

569 tests in 34 files: 469 covered, 99 dropped on purpose, 1 open.

Not listed: `tests/agents/` (the script agents' own tests) and `tests/test_pages_live.mjs` (the Jingles Board's live layer, unchanged, run by `make test-js`).


## test_assigner.py

32 tests: 31 covered, 1 dropped, 0 open.

| Python test | Status | Covered by, or why |
|---|---|---|
| `test_lines_i_wrote_go_to_the_model_and_assign_requests_my_review` | covered | `tests/agents/test_assigner_script.py::test_lines_i_wrote_go_to_the_model_and_assign_requests_my_review` |
| `test_model_skip_is_recorded_without_a_request` | covered | `tests/agents/test_assigner_script.py::test_model_skip_is_recorded_without_a_request` |
| `test_nothing_connecting_me_skips_without_the_model` | covered | `tests/agents/test_assigner_script.py::test_nothing_connecting_me_skips_without_the_model` |
| `test_a_mention_assigns_without_the_model` | covered | `tests/agents/test_assigner_script.py::test_a_mention_assigns_without_the_model` |
| `test_a_mention_in_code_does_not_count` | covered | `tests/agents/test_assigner_script.py::test_a_mention_in_code_does_not_count` |
| `test_a_sensitive_path_assigns` | covered | `tests/agents/test_assigner_script.py::test_a_sensitive_path_assigns` |
| `test_reverting_my_commit_assigns` | covered | `tests/agents/test_assigner_script.py::test_reverting_my_commit_assigns` |
| `test_reverting_my_pr_assigns` | covered | `tests/agents/test_assigner_script.py::test_reverting_my_pr_assigns` |
| `test_an_approval_covers_it` | covered | `tests/agents/test_assigner_script.py::test_an_approval_covers_it` |
| `test_a_bot_approval_does_not_cover_it` | covered | `tests/agents/test_assigner_script.py::test_a_bot_approval_does_not_cover_it` |
| `test_a_bigger_owner_reviewing_covers_it` | covered | `tests/agents/test_assigner_script.py::test_a_bigger_owner_reviewing_covers_it` |
| `test_the_default_branch_comes_from_github_not_the_mirror_head` | covered | `tests/agents/test_assigner_script.py::test_the_default_branch_comes_from_github_not_the_mirror_head` |
| `test_a_base_branch_of_mine_is_building_on_my_work` | covered | `tests/agents/test_assigner_script.py::test_a_base_branch_of_mine_is_building_on_my_work` |
| `test_linked_discussion_i_took_part_in_is_evidence` | covered | `tests/agents/test_assigner_script.py::test_linked_discussion_i_took_part_in_is_evidence` |
| `test_a_reference_to_nothing_is_skipped_not_unknown` | covered | `tests/agents/test_assigner_script.py::test_a_reference_to_nothing_is_skipped_not_unknown` |
| `test_a_bot_mention_does_not_assign` | covered | `tests/agents/test_assigner_script.py::test_a_bot_mention_does_not_assign` |
| `test_codeowners_and_past_reviews_are_evidence` | covered | `tests/agents/test_assigner_script.py::test_codeowners_and_past_reviews_are_evidence` |
| `test_commit_emails_resolve_once_through_the_api` | covered | `tests/agents/test_assigner_script.py::test_commit_emails_resolve_once_through_the_api_and_are_kept` (kept across PRs in the keyed record commit_emails) |
| `test_an_email_github_cant_resolve_is_tried_once_per_decision` | covered | `tests/agents/test_assigner_script.py::test_an_email_github_cant_resolve_is_tried_once_per_decision` |
| `test_candidates_leave_out_drafts_mine_requested_and_decided` | covered | `tests/agents/test_assigner_script.py::test_no_candidate_is_decided` (and the grant's subjects and pr-assigner.md's candidate trigger (engine/internal/e2e/scenarios_test.go:TestAssignerRequestsMe)) |
| `test_a_pr_that_requested_me_before_is_no_candidate` | covered | `tests/agents/test_assigner_script.py::test_a_pr_that_requested_me_before_is_no_candidate` |
| `test_bad_replies_record_an_error_after_three_tries` | covered | `tests/agents/test_assigner_script.py::test_bad_replies_record_an_error_after_three_tries` |
| `test_llm_failure_alerts_and_skips_the_model_for_the_cycle` | covered | `tests/agents/test_assigner_script.py::test_a_model_failure_leaves_the_head_undecided` (the engine reruns it with backoff, then hourly while the head is unchanged, as each poll asked again: engine/internal/adapter/github/enginetest/retry_test.go:TestRetries (a script keeps retrying hourly after the backoff); skipping the model for the rest of a cycle is a per-cycle cap, dropped) |
| `test_a_refused_request_records_an_error` | covered | `tests/agents/test_assigner_script.py::test_a_refused_request_records_an_error` |
| `test_poller_requests_and_the_next_poll_starts_the_reviewer` | covered | `engine/internal/e2e/scenarios_test.go:TestAssignerRequestsMe` (the request, then the reviewer's first_request run) |
| `test_digest_says_why_i_was_self_assigned` | dropped | the digest goes with Chime (Decisions: alerts and Slack) |
| `test_parse_reply_takes_the_last_line` | covered | `tests/agents/test_assigner_script.py::test_parse_reply_takes_the_last_line` |
| `test_no_rule_skip_when_the_lookup_budget_runs_out` | covered | `tests/agents/test_assigner_script.py::test_no_rule_skip_when_the_lookup_budget_runs_out` |
| `test_glob_regex` | covered | `tests/agents/test_script_shared.py::test_glob_regex` |
| `test_codeowners_last_match_wins_and_gitignore_anchoring` | covered | `tests/agents/test_assigner_script.py::test_codeowners_last_match_wins_and_gitignore_anchoring` |
| `test_references_and_mentions_skip_code` | covered | `tests/agents/test_assigner_script.py::test_references_and_mentions_skip_code` |
| `test_old_ranges_and_go_symbols` | covered | `tests/agents/test_assigner_script.py::test_old_ranges_and_go_symbols` |

## test_build_pages.py

29 tests: 29 covered, 0 dropped, 0 open.

| Python test | Status | Covered by, or why |
|---|---|---|
| `test_fetch_pages_until_older_than_the_window` | covered | `tests/test_build_pages.py::test_fetch_pages_until_older_than_the_window` (the Jingles Board is unchanged, and this test stays in make test) |
| `test_token_is_sent_and_rate_limits_are_waited_out` | covered | `tests/test_build_pages.py::test_token_is_sent_and_rate_limits_are_waited_out` (the Jingles Board is unchanged, and this test stays in make test) |
| `test_graphql_errors_fail_the_build` | covered | `tests/test_build_pages.py::test_graphql_errors_fail_the_build` (the Jingles Board is unchanged, and this test stays in make test) |
| `test_start_is_ready_for_review_for_a_draft_start` | covered | `tests/test_build_pages.py::test_start_is_ready_for_review_for_a_draft_start` (the Jingles Board is unchanged, and this test stays in make test) |
| `test_first_review_skips_bots_and_the_author` | covered | `tests/test_build_pages.py::test_first_review_skips_bots_and_the_author` (the Jingles Board is unchanged, and this test stays in make test) |
| `test_my_first_review_counts_from_a_team_request` | covered | `tests/test_build_pages.py::test_my_first_review_counts_from_a_team_request` (the Jingles Board is unchanged, and this test stays in make test) |
| `test_my_prs_time_to_merge` | covered | `tests/test_build_pages.py::test_my_prs_time_to_merge` (the Jingles Board is unchanged, and this test stays in make test) |
| `test_window_boundaries` | covered | `tests/test_build_pages.py::test_window_boundaries` (the Jingles Board is unchanged, and this test stays in make test) |
| `test_verdict_is_from_my_latest_marked_review` | covered | `tests/test_build_pages.py::test_verdict_is_from_my_latest_marked_review` (the Jingles Board is unchanged, and this test stays in make test) |
| `test_without_a_verdict_the_detail_says_why` | covered | `tests/test_build_pages.py::test_without_a_verdict_the_detail_says_why` (the Jingles Board is unchanged, and this test stays in make test) |
| `test_a_team_review_request_is_my_move` | covered | `tests/test_build_pages.py::test_a_team_review_request_is_my_move` (the Jingles Board is unchanged, and this test stays in make test) |
| `test_my_pr_with_a_continue_verdict_is_my_move` | covered | `tests/test_build_pages.py::test_my_pr_with_a_continue_verdict_is_my_move` (the Jingles Board is unchanged, and this test stays in make test) |
| `test_my_changes_needed_verdict_on_their_pr_is_their_move` | covered | `tests/test_build_pages.py::test_my_changes_needed_verdict_on_their_pr_is_their_move` (the Jingles Board is unchanged, and this test stays in make test) |
| `test_running_ci_without_a_verdict_is_waiting_on_ci` | covered | `tests/test_build_pages.py::test_running_ci_without_a_verdict_is_waiting_on_ci` (the Jingles Board is unchanged, and this test stays in make test) |
| `test_a_ready_to_merge_verdict_is_ready_to_merge` | covered | `tests/test_build_pages.py::test_a_ready_to_merge_verdict_is_ready_to_merge` (the Jingles Board is unchanged, and this test stays in make test) |
| `test_prs_waiting_on_reviewers_are_their_move` | covered | `tests/test_build_pages.py::test_prs_waiting_on_reviewers_are_their_move` (the Jingles Board is unchanged, and this test stays in make test) |
| `test_wait_clock_durations` | covered | `tests/test_build_pages.py::test_wait_clock_durations` (the Jingles Board is unchanged, and this test stays in make test) |
| `test_only_my_move_colors_the_clock` | covered | `tests/test_build_pages.py::test_only_my_move_colors_the_clock` (the Jingles Board is unchanged, and this test stays in make test) |
| `test_daily_medians_and_share_within_target` | covered | `tests/test_build_pages.py::test_daily_medians_and_share_within_target` (the Jingles Board is unchanged, and this test stays in make test) |
| `test_sparkline_skips_empty_days` | covered | `tests/test_build_pages.py::test_sparkline_skips_empty_days` (the Jingles Board is unchanged, and this test stays in make test) |
| `test_durations` | covered | `tests/test_build_pages.py::test_durations` (the Jingles Board is unchanged, and this test stays in make test) |
| `test_page_shows_public_data_escaped_and_theme_toggle` | covered | `tests/test_build_pages.py::test_page_shows_public_data_escaped_and_theme_toggle` (the Jingles Board is unchanged, and this test stays in make test) |
| `test_page_carries_what_the_live_layer_needs` | covered | `tests/test_build_pages.py::test_page_carries_what_the_live_layer_needs` (the Jingles Board is unchanged, and this test stays in make test) |
| `test_every_link_opens_in_a_new_tab` | covered | `tests/test_build_pages.py::test_every_link_opens_in_a_new_tab` (the Jingles Board is unchanged, and this test stays in make test) |
| `test_the_target_is_configurable` | covered | `tests/test_build_pages.py::test_the_target_is_configurable` (the Jingles Board is unchanged, and this test stays in make test) |
| `test_live_tests_mirror_the_embedded_patterns` | covered | `tests/test_build_pages.py::test_live_tests_mirror_the_embedded_patterns` (the Jingles Board is unchanged, and this test stays in make test) |
| `test_main_writes_index` | covered | `tests/test_build_pages.py::test_main_writes_index` (the Jingles Board is unchanged, and this test stays in make test) |
| `test_pages_workflow_is_pinned_and_scoped` | covered | `tests/test_build_pages.py::test_pages_workflow_is_pinned_and_scoped` (the Jingles Board is unchanged, and this test stays in make test) |
| `test_pages_ticker_keeps_one_self_renewing_rebuild_loop` | covered | `tests/test_build_pages.py::test_pages_ticker_keeps_one_self_renewing_rebuild_loop` (the Jingles Board is unchanged, and this test stays in make test) |

## test_chime_digest.py

15 tests: 0 covered, 15 dropped, 0 open.

| Python test | Status | Covered by, or why |
|---|---|---|
| `test_held_reviews_say_what_they_wait_for` | dropped | Chime's Slack bot goes (Decisions: alerts and Slack); the digest, commands, and summaries come back as later agents |
| `test_sections_and_block_kit` | dropped | Chime's Slack bot goes (Decisions: alerts and Slack); the digest, commands, and summaries come back as later agents |
| `test_empty_sections_omitted` | dropped | Chime's Slack bot goes (Decisions: alerts and Slack); the digest, commands, and summaries come back as later agents |
| `test_status_line_counts_runs_spend_and_pause` | dropped | Chime's Slack bot goes (Decisions: alerts and Slack); the digest, commands, and summaries come back as later agents |
| `test_snoozed_and_closed_prs_left_out` | dropped | Chime's Slack bot goes (Decisions: alerts and Slack); the digest, commands, and summaries come back as later agents |
| `test_llm_failure_falls_back_to_titles_once` | dropped | Chime's Slack bot goes (Decisions: alerts and Slack); the digest, commands, and summaries come back as later agents |
| `test_window_defaults_to_24h_then_follows_scheduled_digest` | dropped | Chime's Slack bot goes (Decisions: alerts and Slack); the digest, commands, and summaries come back as later agents |
| `test_on_demand_digest_does_not_shrink_next_window` | dropped | Chime's Slack bot goes (Decisions: alerts and Slack); the digest, commands, and summaries come back as later agents |
| `test_failed_send_keeps_window` | dropped | Chime's Slack bot goes (Decisions: alerts and Slack); the digest, commands, and summaries come back as later agents |
| `test_long_sections_split_under_slack_limit` | dropped | Chime's Slack bot goes (Decisions: alerts and Slack); the digest, commands, and summaries come back as later agents |
| `test_plain_digest_has_same_sections_without_block_kit` | dropped | Chime's Slack bot goes (Decisions: alerts and Slack); the digest, commands, and summaries come back as later agents |
| `test_plain_sender_gets_plain_digest` | dropped | Chime's Slack bot goes (Decisions: alerts and Slack); the digest, commands, and summaries come back as later agents |
| `test_plain_empty_digest` | dropped | Chime's Slack bot goes (Decisions: alerts and Slack); the digest, commands, and summaries come back as later agents |
| `test_lists_what_jingles_did_on_issues` | dropped | Chime's Slack bot goes (Decisions: alerts and Slack); the digest, commands, and summaries come back as later agents |
| `test_a_backfill_day_of_issue_actions_is_counted_past_the_cap` | dropped | Chime's Slack bot goes (Decisions: alerts and Slack); the digest, commands, and summaries come back as later agents |

## test_chime_llm.py

6 tests: 3 covered, 3 dropped, 0 open.

| Python test | Status | Covered by, or why |
|---|---|---|
| `test_complete_sends_anthropic_messages_request` | covered | `engine/internal/llm/llm_test.go:TestGate` (the gate's and judge's Messages request) |
| `test_complete_raises_llm_error` | covered | `engine/internal/llm/llm_test.go:TestErrors` |
| `test_complete_wraps_transport_errors` | covered | `engine/internal/llm/llm_test.go:TestErrors` |
| `test_pr_summary_cached_per_head_sha` | dropped | digest summaries go with Chime (Decisions: alerts and Slack) |
| `test_issue_summary_key_tracks_edits` | dropped | digest summaries go with Chime (Decisions: alerts and Slack) |
| `test_failed_summary_is_not_cached` | dropped | digest summaries go with Chime (Decisions: alerts and Slack) |

## test_chime_pings.py

4 tests: 4 covered, 0 dropped, 0 open.

| Python test | Status | Covered by, or why |
|---|---|---|
| `test_quiet_hours_wrap_midnight` | covered | `engine/internal/adapter/github/loadtest/config_doc_test.go:TestDefaultsAndHelpers` (InQuietHours across midnight) |
| `test_quiet_hours_disabled` | covered | `engine/internal/adapter/github/loadtest/config_doc_test.go:TestDefaultsAndHelpers` (quiet_hours: "") |
| `test_ping_sends_outside_quiet_hours_and_holds_inside` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (quiet hours hold pings until they end)` |
| `test_ping_never_raises` | covered | `engine/internal/adapter/github/enginetest/pings_test.go:TestAPingThatFailsDoesNotStopTheOthers` |

## test_chime_scheduler.py

7 tests: 0 covered, 7 dropped, 0 open.

| Python test | Status | Covered by, or why |
|---|---|---|
| `test_next_digest_at_dst` | dropped | the digest's scheduler goes with Chime (Decisions: alerts and Slack) |
| `test_last_digest_slot` | dropped | the digest's scheduler goes with Chime (Decisions: alerts and Slack) |
| `test_missed_digest` | dropped | the digest's scheduler goes with Chime (Decisions: alerts and Slack) |
| `test_run_forever_fires_daily_across_dst` | dropped | the digest's scheduler goes with Chime (Decisions: alerts and Slack) |
| `test_run_forever_catches_up_once` | dropped | the digest's scheduler goes with Chime (Decisions: alerts and Slack) |
| `test_failed_digest_retries_every_15_minutes` | dropped | the digest's scheduler goes with Chime (Decisions: alerts and Slack) |
| `test_failed_digest_retries_stop_at_next_slot` | dropped | the digest's scheduler goes with Chime (Decisions: alerts and Slack) |

## test_chime_sender.py

9 tests: 7 covered, 2 dropped, 0 open.

| Python test | Status | Covered by, or why |
|---|---|---|
| `test_posts_message_variable_as_json` | covered | `engine/internal/adapter/slack/slack_test.go:TestNotifyRetriesAndNeverShowsTheURL` |
| `test_long_message_split_on_lines_in_order` | dropped | the minimal sink cuts a message at 3,500 characters, keeping its link (alert_test.go:TestFormatKeepsTheURL); only the digest was long |
| `test_short_message_has_no_label_and_overlong_line_is_cut` | covered | `engine/internal/alert/alert_test.go:TestFormatKeepsTheURL` (no part labels; an overlong message is cut) |
| `test_retries_429_and_5xx_respecting_retry_after` | covered | `engine/internal/adapter/slack/slack_test.go:TestNotifyRetriesAndNeverShowsTheURL` |
| `test_gives_up_after_a_few_tries_without_leaking_url` | covered | `engine/internal/adapter/slack/slack_test.go:TestNotifyRetriesAndNeverShowsTheURL` |
| `test_client_error_is_not_retried` | covered | `engine/internal/adapter/slack/slack_test.go:TestNotifyRetriesAndNeverShowsTheURL` |
| `test_httpx_request_logs_are_redacted` | covered | `engine/internal/adapter/slack/slack_test.go:TestNotifyRetriesAndNeverShowsTheURL` (transport errors drop the URL) |
| `test_webhook_url_must_be_slack` | covered | `engine/internal/adapter/github/loadtest/config_doc_test.go:TestDefaultsAndHelpers` (SlackWebhookURL) |
| `test_slack_mode_defaults_to_webhook_and_app_needs_dm_user` | dropped | the Slack app mode goes with Chime; the sink is a webhook or a GitHub issue |

## test_chime_slack.py

14 tests: 2 covered, 12 dropped, 0 open.

| Python test | Status | Covered by, or why |
|---|---|---|
| `test_alert_rate_limited_per_kind_per_hour` | covered | `engine/internal/alert/alert_test.go:TestLimitedSendsOneOfAKindPerHour` |
| `test_alert_never_raises_and_retries_after_failed_send` | covered | `engine/internal/alert/alert_test.go:TestLimitedSendsOneOfAKindPerHour` (a failed send does not stamp the kind; the engine logs it) |
| `test_only_owner_may_run_commands` | dropped | Chime's Slack bot goes (Decisions: alerts and Slack); the digest, commands, and summaries come back as later agents |
| `test_pause_resume` | dropped | Chime's Slack bot goes (Decisions: alerts and Slack); the digest, commands, and summaries come back as later agents |
| `test_status_counts_and_spend` | dropped | Chime's Slack bot goes (Decisions: alerts and Slack); the digest, commands, and summaries come back as later agents |
| `test_status_for_pr` | dropped | Chime's Slack bot goes (Decisions: alerts and Slack); the digest, commands, and summaries come back as later agents |
| `test_status_for_unknown_or_bad_url` | dropped | Chime's Slack bot goes (Decisions: alerts and Slack); the digest, commands, and summaries come back as later agents |
| `test_digest_command_and_unavailable` | dropped | Chime's Slack bot goes (Decisions: alerts and Slack); the digest, commands, and summaries come back as later agents |
| `test_send_dm_goes_to_owner` | dropped | Chime's Slack bot goes (Decisions: alerts and Slack); the digest, commands, and summaries come back as later agents |
| `test_slash_command_replies_ephemeral` | dropped | Chime's Slack bot goes (Decisions: alerts and Slack); the digest, commands, and summaries come back as later agents |
| `test_dm_digest_command_sends_digest_without_moving_window` | dropped | Chime's Slack bot goes (Decisions: alerts and Slack); the digest, commands, and summaries come back as later agents |
| `test_dm_from_others_and_bot_echoes_ignored` | dropped | Chime's Slack bot goes (Decisions: alerts and Slack); the digest, commands, and summaries come back as later agents |
| `test_connect_retries_with_backoff` | dropped | Chime's Slack bot goes (Decisions: alerts and Slack); the digest, commands, and summaries come back as later agents |
| `test_stop_ends_connect_retries` | dropped | Chime's Slack bot goes (Decisions: alerts and Slack); the digest, commands, and summaries come back as later agents |

## test_ci_approver.py

25 tests: 20 covered, 5 dropped, 0 open.

| Python test | Status | Covered by, or why |
|---|---|---|
| `test_ordinary_code_goes_to_the_model_and_suggest_mode_only_tells_me` | covered | `tests/agents/test_ci_approver_script.py::test_ordinary_code_goes_to_the_model_and_suggest_mode_only_tells_me` |
| `test_auto_mode_approves_what_the_model_finds_safe` | covered | `tests/agents/test_ci_approver_script.py::test_auto_mode_approves_what_the_model_finds_safe` |
| `test_not_safe_escalates_with_the_concerns_even_in_auto_mode` | covered | `tests/agents/test_ci_approver_script.py::test_not_safe_escalates_with_the_concerns_even_in_auto_mode` |
| `test_a_dependency_change_is_pointed_out_to_the_model` | covered | `tests/agents/test_ci_approver_script.py::test_a_dependency_change_is_pointed_out_to_the_model` |
| `test_bad_replies_retry_then_record_an_error` | covered | `tests/agents/test_ci_approver_script.py::test_bad_replies_record_an_error_that_needs_my_look` |
| `test_model_down_skips_the_rest_of_the_cycle` | covered | `tests/agents/test_ci_approver_script.py::test_a_model_failure_leaves_the_head_undecided` (the engine reruns it with backoff, then hourly while the head is unchanged (retry_test.go:TestRetries (a script keeps retrying hourly after the backoff)); the per-cycle skip is a per-cycle cap, dropped) |
| `test_what_a_person_must_see_escalates_without_the_model` | covered | `tests/agents/test_ci_approver_script.py::test_what_a_person_must_see_escalates_without_the_model` |
| `test_a_diff_too_long_to_judge_escalates` | covered | `tests/agents/test_ci_approver_script.py::test_a_diff_too_long_to_judge_escalates` |
| `test_a_new_account_with_no_contributions_escalates` | covered | `tests/agents/test_ci_approver_script.py::test_a_new_account_with_no_contributions_escalates` |
| `test_a_new_account_that_contributed_goes_to_the_model` | covered | `tests/agents/test_ci_approver_script.py::test_a_new_account_that_contributed_goes_to_the_model` |
| `test_docs_only_are_approved_without_the_model` | covered | `tests/agents/test_ci_approver_script.py::test_docs_only_are_approved_without_the_model` |
| `test_merging_the_base_branch_keeps_the_approval_without_the_model` | covered | `tests/agents/test_ci_approver_script.py::test_merging_the_base_branch_keeps_the_approval_without_the_model` |
| `test_a_new_push_is_judged_on_what_changed_since_the_approval` | covered | `tests/agents/test_ci_approver_script.py::test_a_new_push_is_judged_on_what_changed_since_the_approval` |
| `test_a_new_push_that_touches_ci_escalates_again` | covered | `tests/agents/test_ci_approver_script.py::test_a_new_push_that_touches_ci_escalates_again` |
| `test_candidates` | covered | `tests/agents/test_ci_approver_script.py::test_no_candidate_is_decided` (and pr-ci-approver.md's held trigger and the grant's subjects (engine/internal/e2e/scenarios_test.go:TestCIApproverSuggests); the per-cycle cap is dropped) |
| `test_runs_approved_on_github_are_recorded_as_someone_elses` | covered | `tests/agents/test_ci_approver_script.py::test_runs_i_approved_on_github_are_recorded_when_they_leave_the_hold` (the released trigger brings the script back: engine/internal/adapter/github/enginetest/scripts_test.go:TestShippedScriptAgents) |
| `test_a_push_before_the_approval_leaves_the_runs_held` | covered | `tests/agents/test_ci_approver_script.py::test_a_push_before_the_approval_leaves_the_runs_held` |
| `test_a_token_without_actions_write_alerts_and_tells_me` | covered | `tests/agents/test_ci_approver_script.py::test_a_refused_approval_tells_me` (through the ci_approve_failed ping) |
| `test_no_agent_config_means_no_decision` | dropped | the criteria ship in the pinned agents ConfigMap with the script, so a run always has them (tests/agents/test_assigner_script.py::test_the_criteria_are_the_agent_files_body) |
| `test_approve_command_approves_whatever_the_verdict` | dropped | /approveci goes with the control issue (Decisions); approve on GitHub, which the CI approver records |
| `test_approve_command_on_an_undecided_head_records_my_decision` | dropped | /approveci goes with the control issue (Decisions) |
| `test_parse_reply_reads_the_last_line` | covered | `tests/agents/test_ci_approver_script.py::test_parse_reply_reads_the_last_line` |
| `test_the_poller_decides_and_refetches_held_prs` | covered | `engine/internal/e2e/scenarios_test.go:TestCIApproverSuggests` (held CI is re-snapshotted every cycle: engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (CI awaiting approval keeps the hold shut)) |
| `test_approveci_on_the_control_issue` | dropped | the control issue goes at cutover (Decisions) |
| `test_the_digest_says_ci_waits_for_approval` | dropped | the digest goes with Chime (Decisions: alerts and Slack) |

## test_control.py

11 tests: 0 covered, 11 dropped, 0 open.

| Python test | Status | Covered by, or why |
|---|---|---|
| `test_reads_the_configured_issue` | dropped | the control issue goes at cutover (Decisions); pause is config `paused:`, the rest later Slack bot commands |
| `test_pause_and_resume_are_confirmed_with_a_link` | dropped | the control issue goes at cutover (Decisions); pause is config `paused:`, the rest later Slack bot commands |
| `test_digest_is_on_demand_and_keeps_the_window` | dropped | the control issue goes at cutover (Decisions); pause is config `paused:`, the rest later Slack bot commands |
| `test_only_my_comments_count` | dropped | the control issue goes at cutover (Decisions); pause is config `paused:`, the rest later Slack bot commands |
| `test_anything_else_is_ignored_silently` | dropped | the control issue goes at cutover (Decisions); pause is config `paused:`, the rest later Slack bot commands |
| `test_each_comment_acts_once_across_restarts` | dropped | the control issue goes at cutover (Decisions); pause is config `paused:`, the rest later Slack bot commands |
| `test_rereview_queues_a_manual_reviewer_run` | dropped | the control issue goes at cutover (Decisions); pause is config `paused:`, the rest later Slack bot commands |
| `test_rereview_is_refused_outside_watched_open_prs` | dropped | the control issue goes at cutover (Decisions); pause is config `paused:`, the rest later Slack bot commands |
| `test_empty_issue_disables_polling` | dropped | the control issue goes at cutover (Decisions); pause is config `paused:`, the rest later Slack bot commands |
| `test_bad_issue_is_rejected_by_config` | dropped | the control issue goes at cutover (Decisions); pause is config `paused:`, the rest later Slack bot commands |
| `test_the_poller_reads_the_control_issue_every_cycle` | dropped | the control issue goes at cutover (Decisions); pause is config `paused:`, the rest later Slack bot commands |

## test_controller.py

3 tests: 1 covered, 2 dropped, 0 open.

| Python test | Status | Covered by, or why |
|---|---|---|
| `test_main_serves_health_and_stops_on_sigterm` | covered | `engine/cmd/jingles-controller/main_test.go:TestServesHealthAndStopsOnCancel` |
| `test_controller_module_does_not_load_slack_bolt` | dropped | there is no Slack bot to load (Decisions: alerts and Slack) |
| `test_control_issue_is_read_with_the_read_only_token` | dropped | the control issue goes at cutover (Decisions) |

## test_core_fix_payload.py

3 tests: 0 covered, 3 dropped, 0 open.

| Python test | Status | Covered by, or why |
|---|---|---|
| `test_parse_fix_keeps_known_fields_only` | dropped | $FIX_OUT goes; the fixer pushes, replies, and comments through api-proxy (Part 4), and its result is core.RunResult |
| `test_parse_fix_rejects` | dropped | $FIX_OUT goes; the fixer pushes, replies, and comments through api-proxy (Part 4), and its result is core.RunResult |
| `test_run_result_round_trips_fix_fields` | dropped | $FIX_OUT goes; the fixer pushes, replies, and comments through api-proxy (Part 4), and its result is core.RunResult |

## test_core_github.py

40 tests: 39 covered, 1 dropped, 0 open.

| Python test | Status | Covered by, or why |
|---|---|---|
| `test_list_open_prs_follows_pagination_and_sends_auth` | covered | `engine/internal/adapter/github/client/list_test.go:TestListPagesAreConditionalEach` (the read token: client_test.go:TestTokens) |
| `test_etag_304_reuses_cached_body_and_pages` | covered | `engine/internal/adapter/github/client/client_test.go:TestConditionalGet` (per page: list_test.go:TestListPagesAreConditionalEach) |
| `test_get_pr_builds_full_snapshot` | covered | `engine/internal/adapter/github/client/snapshot_test.go:TestPRSnapshot` |
| `test_mergeable_mapping` | covered | `engine/internal/adapter/github/client/snapshot_test.go:TestPRStates` |
| `test_get_pr_reads_pull_request_runs_awaiting_approval` | covered | `engine/internal/adapter/github/client/snapshot_test.go:TestCI` (held pull_request runs only) |
| `test_get_pr_without_actions_read_has_no_held_runs` | covered | `engine/internal/adapter/github/client/snapshot_test.go:TestCI` (a 403 on Actions reads as no held runs) |
| `test_approve_workflow_run_posts_to_the_run` | covered | `engine/internal/e2e/scenarios_test.go:TestCIApproverSuggests` (the CI approver posts actions/runs/{id}/approve through api-proxy, scope held-at-head; tests/agents/test_ci_approver_script.py::test_auto_mode_approves_what_the_model_finds_safe) |
| `test_get_pr_ignores_superseded_runs_and_earlier_attempts` | covered | `engine/internal/adapter/github/client/snapshot_test.go:TestCI` |
| `test_get_pr_keeps_same_named_checks_of_other_workflows` | covered | `engine/internal/adapter/github/client/snapshot_test.go:TestCI` |
| `test_get_pr_without_actions_access_still_drops_earlier_attempts` | covered | `engine/internal/adapter/github/client/snapshot_test.go:TestCI` |
| `test_get_pr_diff_uses_diff_media_type` | dropped | the controller no longer reads diffs; the script agents diff on the mirror, and an agent's own Accept header passes through api-proxy (proxy/reads.go acceptHeader) |
| `test_list_issues_skips_prs_and_sends_since` | covered | `engine/internal/adapter/github/client/list_test.go:TestListIssuesSkipsPRs` (the closed listing's since: list_test.go:TestListClosed) |
| `test_get_user_teams` | covered | `engine/internal/adapter/github/client/snapshot_test.go:TestTeamsAreCachedForADay` |
| `test_post_review_sends_one_review` | covered | `engine/internal/adapter/github/review/review_test.go:TestAutoPostsTheReviewAsSent` (one review per run: grant max 1) |
| `test_dismiss_review_and_reactions_use_rest` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (a non-READY review of a newer head dismisses Jingles' older approvals)` (reactions: scopes_test.go:TestScopeReactable) |
| `test_review_threads_pages_through_graphql_and_resolves` | covered | `engine/internal/adapter/github/client/pages_test.go:TestQueryPages` (resolves: scopes_test.go:TestScopeOwn, threads: marked_test.go:TestMarkedThreads) |
| `test_graphql_errors_raise` | covered | `engine/internal/adapter/github/client/pages_test.go:TestQuerySurfacesErrors` |
| `test_find_review_matches_only_a_final_marker_line` | covered | `engine/internal/adapter/github/client/marked_test.go:TestFindMarked` |
| `test_post_review_rejection_raises_without_retry` | covered | `engine/internal/adapter/github/review/review_test.go:TestRefusedReviewIsReportedAndAlertedOnce` |
| `test_error_mapping` | covered | `engine/internal/adapter/github/client/client_test.go:TestErrorMapping` |
| `test_rate_limit_backs_off_then_retries` | covered | `engine/internal/adapter/github/client/client_test.go:TestRateLimits` |
| `test_rate_limit_too_long_raises_not_auth` | covered | `engine/internal/adapter/github/client/client_test.go:TestRateLimitGivesUp` |
| `test_server_errors_and_transport_errors_are_retried_for_get` | covered | `engine/internal/adapter/github/client/client_test.go:TestRetries` |
| `test_persistent_server_error_raises` | covered | `engine/internal/adapter/github/client/client_test.go:TestRetries` |
| `test_create_pending_review_sends_no_event` | covered | `engine/internal/adapter/github/review/review_test.go:TestManualCreatesMyPendingReview` |
| `test_my_pending_review_is_mine_and_pending` | covered | `engine/internal/adapter/github/review/review_test.go:TestMyOwnPendingReviewIsNeverTouched` |
| `test_get_review_and_a_deleted_one` | covered | `engine/internal/adapter/github/review/review_test.go:TestDeletedPendingReviewIsDiscarded` |
| `test_delete_pending_review` | covered | `engine/internal/adapter/github/review/review_test.go:TestAnOlderAgentPendingReviewIsReplaced` |
| `test_list_review_comments_falls_back_to_original_line` | covered | `engine/internal/adapter/github/review/review_test.go:TestFeedbackMatchesByPositionWithoutALine` |
| `test_anonymous_client_sends_no_token_and_fails_fast_on_rate_limit` | covered | `engine/internal/adapter/github/client/client_test.go:TestRateLimitGivesUp` (anonymous with no wait allowed; no token: client_test.go:TestTokens) |
| `test_reply_and_pr_comment` | covered | `engine/internal/adapter/github/scopetest/scopes_test.go:TestGrantsBindAgents` (the fixer's PR comment, at most one; replies in engine/internal/e2e/scenarios_test.go:TestMyPRLoop) |
| `test_failed_job_logs_follow_the_redirect_without_the_token` | covered | `engine/internal/adapter/github/ghapi/proxy_test.go:TestReads` (redirects only to declared hosts, without a token, the last 64 KiB) |
| `test_rerun_failed_jobs_only_once_per_run` | covered | `engine/internal/adapter/github/scopetest/scopes_test.go:TestScopeOnce` |
| `test_request_review_posts_the_login` | covered | `engine/internal/e2e/scenarios_test.go:TestAssignerRequestsMe` (scope me-once: engine/internal/adapter/github/loadtest/script_grants_test.go) |
| `test_request_review_raises_when_github_refuses` | covered | `tests/agents/test_assigner_script.py::test_a_refused_request_records_an_error` |
| `test_commit_login` | covered | `tests/agents/test_assigner_script.py::test_commit_emails_resolve_once_through_the_api_and_are_kept` |
| `test_get_discussion_collects_pr_participants` | covered | `tests/agents/test_assigner_script.py::test_linked_discussion_i_took_part_in_is_evidence` |
| `test_get_discussion_of_an_issue_skips_review_endpoints` | covered | `tests/agents/test_assigner_script.py::test_linked_discussion_i_took_part_in_is_evidence` (one GraphQL read of issueOrPullRequest) |
| `test_cross_references_read_the_timeline` | covered | `tests/agents/test_assigner_script.py::test_linked_discussion_i_took_part_in_is_evidence` |
| `test_reviewed_prs_searches_reviewed_by` | covered | `tests/agents/test_assigner_script.py::test_codeowners_and_past_reviews_are_evidence` |

## test_core_poller.py

13 tests: 12 covered, 1 dropped, 0 open.

| Python test | Status | Covered by, or why |
|---|---|---|
| `test_poll_observes_prs_and_upserts_issues` | covered | `engine/internal/adapter/github/enginetest/shipped_test.go:TestShippedAgentScenarios (an issue is reviewed at first sight and wakes on edits, losing its owner, and a reopen)` (PRs in every scenario of scenarios_test.go) |
| `test_refetches_only_changed_prs_but_mine_every_cycle` | covered | `engine/internal/adapter/github/client/snapshot_test.go:TestSnapshotCostsNothingWhenUnchanged` (listing changes: list_test.go:TestListPRsReportsChanges; mine every cycle: engine/watch.go toSnapshot, used by scenarios_test.go (a reviewer CONTINUE hands to the fixer only on my PRs)) |
| `test_held_review_is_polled_until_ci_passes_and_ptal_gets_eyes` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (PTAL gets eyes once while held)` |
| `test_held_runs_are_not_refetched_without_the_ci_approver` | dropped | held subjects are re-snapshotted for any agent holding a run, and runs awaiting approval while their CI moves; the extra reads are the price of one generic rule |
| `test_pr_missing_from_open_list_is_refetched_and_done` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (closing drops the hold and reopening wakes it)` (a listing reports a PR gone from it: list_test.go:TestListPRsReportsChanges) |
| `test_teams_refreshed_daily_and_used` | covered | `engine/internal/adapter/github/client/snapshot_test.go:TestTeamsAreCachedForADay` (used: scenarios_test.go (team requests follow review.include_team_requests)) |
| `test_issues_since_last_cycle` | covered | `engine/internal/adapter/github/client/list_test.go:TestListIssuesSkipsPRs` (ETag-cached open listing instead of since=) |
| `test_auth_error_alerts_and_other_repos_continue` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (a repo whose listing fails alerts and spares the other repos)` (a 403 alerts as github_auth) |
| `test_one_pr_error_alerts_and_continues` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (a failed snapshot alerts, is listed again, and spares the others)` |
| `test_poll_sweeps_dormant` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (a held subject goes dormant after 48h and wakes on a change)` (a dormant hold is still re-snapshotted, and green CI releases it: (a dormant hold is released when CI goes green)) |
| `test_run_forever_survives_errors_and_stops` | covered | `engine/cmd/jingles-controller/main_test.go:TestServesHealthAndStopsOnCancel` (Step never returns an error; Run stops on cancel) |
| `test_unexpected_pr_error_is_isolated_and_alerts_after_three_cycles` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (a failed snapshot alerts, is listed again, and spares the others)` (alerts are rate limited hourly instead of after three cycles) |
| `test_failing_repo_does_not_stop_other_repos_or_sweep` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (a repo whose listing fails alerts and spares the other repos)` |

## test_core_statemachine.py

68 tests: 61 covered, 7 dropped, 0 open.

| Python test | Status | Covered by, or why |
|---|---|---|
| `test_hash_ignores_agent_and_bot_activity` | covered | `engine/internal/adapter/github/client/snapshot_test.go:TestHumanActivity` (activity_at leaves out marked and bot activity, which triggers compare) |
| `test_review_request_source` | covered | `engine/internal/adapter/github/client/snapshot_test.go:TestReviewRequests` |
| `test_review_requested_pr_gets_reviewer` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (a new PR is held until CI passes)` |
| `test_other_pr_without_request_is_untracked` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (review requested now and ever)` |
| `test_my_pr_gets_reviewer_with_configured_posting` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (the run context has the grant, posting mode, last head, and a crashed run's calls)` (posting by author: engine/internal/adapter/github/loadtest/config_doc_test.go:TestDefaultsAndHelpers) |
| `test_request_arriving_later_starts_tracking` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (review requested now and ever)` |
| `test_team_request_counts_after_teams_refresh` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (team requests follow review.include_team_requests)` |
| `test_review_requested_ever_is_sticky` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (review requested now and ever)` |
| `test_unchanged_snapshot_does_nothing` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (a marker comment never triggers)` |
| `test_detect_changes_first_sighting` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (first sight after a restart does not rerun)` |
| `test_waiting_wakes_on_update` | covered | `engine/internal/adapter/github/enginetest/shipped_test.go:TestShippedAgentScenarios (an unfinished review wakes on a comment)` |
| `test_marker_loop_guard` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (a marker comment never triggers)` |
| `test_my_own_unmarked_comment_counts` | covered | `engine/internal/adapter/github/client/snapshot_test.go:TestHumanActivity` (my unmarked comments are human activity) |
| `test_comment_older_than_last_run_is_not_new` | covered | `engine/internal/adapter/github/enginetest/shipped_test.go:TestShippedAgentScenarios (an unfinished review wakes on a comment)` (triggers compare activity_at with the agent's last baseline, so an old comment is not new) |
| `test_closed_moves_to_done_and_reopen_wakes` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (closing drops the hold and reopening wakes it)` |
| `test_closed_untracked_pr_moves_to_done` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (closing drops the hold and reopening wakes it)` (no per-PR state: a closed subject is out of every watch) |
| `test_large_pr_is_reviewed` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (a new PR is held until CI passes)` (there is no size rule to skip a PR) |
| `test_snoozed_pr_enqueues_only_on_real_change` | dropped | snooze goes with Chime's commands (dropped on purpose) |
| `test_my_pr_ci_failure_and_conflict_recorded_not_run_in_v0` | dropped | the v0 rule is gone; the fixer runs on CI failures and conflicts per fixer.handle_* (scenarios_test.go: fixer DONE leaves a held review in place) |
| `test_others_pr_ci_failure_is_not_a_trigger` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (a reviewer CONTINUE hands to the fixer only on my PRs)` (the fixer's grant is my PRs, and the reviewer has no CI trigger) |
| `test_mergeable_unknown_keeps_last_known_value` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (a conflict that flickers through UNKNOWN wakes the fixer once)` |
| `test_ci_failure_runs_fixer_when_enabled` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (fixer DONE leaves a held review in place)` |
| `test_ci_failure_waits_for_every_check_and_wakes_blocked_after_a_rerun` | covered | `engine/internal/adapter/github/client/snapshot_test.go:TestCI` (failure reads pending until every check finished; ci_failed fires again after a rerun's pending (pr-fixer.md)) |
| `test_reviewer_outcomes` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (a reviewer CONTINUE hands to the fixer only on my PRs)` |
| `test_my_pr_reviewer_continue_waits_when_fixer_disabled` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (a reviewer CONTINUE hands to the fixer only on my PRs)` |
| `test_failed_run_keeps_state` | covered | `engine/internal/adapter/github/enginetest/retry_test.go:TestRetries` (a failed run changes nothing but is rerun) |
| `test_done_wakes_on_commits_not_comments` | covered | `engine/internal/adapter/github/enginetest/shipped_test.go:TestShippedAgentScenarios (a finished review wakes on a request, not a comment)` (commits: new_code) |
| `test_fixer_loop` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (a reviewer CONTINUE hands to the fixer only on my PRs)` |
| `test_follow_up_after_a_push_targets_the_pushed_commit` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (the review after a fixer push waits for its CI)` (the hold keeps its start when the watch first sees the pushed head, and the review runs on it) |
| `test_push_never_rolls_back_a_newer_head` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (new commits restart the hold)` (runs start on the subject's newest head (engine/runs.go start)) |
| `test_fixer_blocked` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (blocked pings say why, once per head)` (a run that pushed, then blocked: (a ping of a run that pushed waits for the watch to see the push); a blocked implementer: shipped_test.go (a blocked implementer pings); stuck ends: (a hand-off that changed nothing ends stuck)) |
| `test_fixer_round_cap` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (the round cap ends stuck and a person resets it)` (blocked right after the fifth fixer CONTINUE: five rounds, no sixth review, no active run) |
| `test_change_during_run_sets_dirty_and_reruns` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (one active run per subject, queued once)` |
| `test_dirty_failed_run_still_reruns` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (a change during a run that fails still runs)` |
| `test_change_while_queued_does_not_set_dirty` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (one active run per subject, queued once)` |
| `test_dirty_with_fixer_follow_up_enqueues_once` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (one active run per subject, queued once)` (queue keeps one queued run per agent and subject) |
| `test_pr_closed_during_run_gets_no_follow_up` | covered | `engine/internal/adapter/github/enginetest/shipped_test.go:TestShippedAgentScenarios (a PR closed during a run gets no follow-up)` |
| `test_manual_run_on_untracked_pr_keeps_it_untracked` | dropped | manual runs (/rereview) go with the control issue (Decisions) |
| `test_request_during_manual_run_tracks_and_reruns` | dropped | manual runs (/rereview) go with the control issue (Decisions) |
| `test_sweep_dormant_and_wake` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (a held subject goes dormant after 48h and wakes on a change)` (dormancy keeps the hold and stops only the acks, as the sweep left review_held_since) |
| `test_dormant_wakes_to_waiting_on_v0_ci_failure` | dropped | the v0 rule is gone; a CI failure is the fixer's trigger, and dormancy wakes on any change (scenarios_test.go: a held subject goes dormant after 48h and wakes on a change) |
| `test_sweep_skips_untracked_done_and_active` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (dormancy skips subjects with an active run, untracked, and closed)` |
| `test_only_requests_for_me_or_my_teams_trigger` | covered | `engine/internal/adapter/github/client/snapshot_test.go:TestReviewRequests` (only requests of me or my teams count) |
| `test_team_requests_ignored_when_disabled` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (team requests follow review.include_team_requests)` |
| `test_run_finishing_mid_observe_is_not_lost` | dropped | Python's two threads raced on a PR row; one goroutine runs the engine's Step |
| `test_human_comment_on_my_pr_runs_the_fixer` | covered | `engine/internal/adapter/github/enginetest/shipped_test.go:TestShippedAgentScenarios (a person's comment on my PR goes to the fixer)` |
| `test_human_comment_goes_to_reviewer_when_fixer_ignores_comments` | covered | `engine/internal/adapter/github/enginetest/shipped_test.go:TestShippedAgentScenarios (with the fixer ignoring comments, the reviewer takes them)` |
| `test_person_waking_finished_pr_resets_rounds` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (the round cap ends stuck and a person resets it)` |
| `test_ci_failure_waking_done_pr_keeps_rounds` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (the round cap ends stuck and a person resets it)` |
| `test_ready_ping_waits_for_green_ci_and_fires_once` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (the ready ping waits for green CI and no conflict)` |
| `test_ready_ping_right_after_review_when_green` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (a ping goes once per head)` |
| `test_new_commits_are_reviewed_once_ci_passes` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (a new PR is held until CI passes)` |
| `test_red_ci_holds_and_a_new_push_restarts_the_hold` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (new commits restart the hold)` |
| `test_a_head_without_checks_is_reviewed_after_five_minutes` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (no checks for 5 minutes opens the hold)` |
| `test_runs_awaiting_approval_hold_the_review_until_they_pass` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (CI awaiting approval keeps the hold shut)` |
| `test_ignored_checks_dont_hold_a_review` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (ignored checks hold nothing)` |
| `test_first_request_waits_for_ci` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (a new PR is held until CI passes)` |
| `test_comments_and_rerequests_skip_the_gate` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (review requested now and ever)` |
| `test_a_final_review_of_the_held_head_consumes_the_hold` | covered | `engine/internal/adapter/github/enginetest/shipped_test.go:TestShippedAgentScenarios (a final review of the held head consumes the hold; a CONTINUE keeps it)` |
| `test_push_during_a_run_holds_the_follow_up` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (a push during a run holds its review for CI)` |
| `test_held_review_waits_out_a_snooze` | dropped | snooze goes with Chime's commands (dropped on purpose) |
| `test_closing_drops_the_hold` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (closing drops the hold and reopening wakes it)` |
| `test_fixer_push_is_reviewed_once_its_ci_passes` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (the review after a fixer push waits for its CI)` |
| `test_fixer_done_while_a_review_is_held_keeps_the_loop_open` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (fixer DONE leaves a held review in place)` |
| `test_no_ready_ping_with_a_conflict_or_for_others` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (the ready ping waits for green CI and no conflict)` |
| `test_blocked_and_rejected_pings` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (blocked pings say why, once per head)` and `(rejected pings say why)` |
| `test_blocked_ping_once_per_head` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (blocked pings say why, once per head)` |
| `test_round_cap_ping` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (the round cap ends stuck and a person resets it)` (the blocked ping says 5 of 5 rounds used) |

## test_deploy_configure.py

20 tests: 17 covered, 3 dropped, 0 open.

| Python test | Status | Covered by, or why |
|---|---|---|
| `test_renders_overlay_without_printing_secrets` | covered | `engine/deploy/configure/configure_test.go:TestRender` |
| `test_app_mode_renders_tokens_and_dm_user` | dropped | the Slack app mode goes with Chime; the sink is a webhook or a GitHub issue (Decisions: alerts and Slack) |
| `test_slack_keys_required_per_mode` | covered | `engine/deploy/configure/configure_test.go:TestRenderRefuses (github sink)` (each sink's keys; the app mode is gone) |
| `test_bad_webhook_url_fails_without_printing_it` | covered | `engine/deploy/configure/configure_test.go:TestRenderRefuses (bad webhook)` |
| `test_unknown_slack_mode_fails` | dropped | the Slack app mode goes with Chime; the sink is a webhook or a GitHub issue (Decisions: alerts and Slack) |
| `test_missing_and_placeholder_values_fail_clearly` | covered | `engine/deploy/configure/configure_test.go:TestRenderRefuses (placeholder)` |
| `test_status_page_keys_are_ignored_and_control_issue_can_be_disabled` | covered | `engine/deploy/configure/configure_test.go:TestRenderValues` (old keys are ignored with a note; the control issue is gone (Decisions)) |
| `test_bad_control_issue_fails` | dropped | the control issue goes at cutover (Decisions) |
| `test_unknown_key_fails` | covered | `engine/deploy/configure/configure_test.go:TestRenderRefuses (unknown key)` |
| `test_storage_class_is_required` | covered | `engine/deploy/configure/configure_test.go:TestRenderValues` (no storage class) |
| `test_bad_deps_cidr_fails` | covered | `engine/deploy/configure/configure_test.go:TestRenderRefuses (bad deps cidr)` |
| `test_image_must_be_a_sha_tag_or_digest` | covered | `engine/deploy/configure/configure_test.go:TestRenderRefuses (moving tag)` |
| `test_image_digest_renders` | covered | `engine/deploy/configure/configure_test.go:TestRenderValues` |
| `test_fixer_is_off_by_default_and_on_enables_it_for_me` | covered | `engine/deploy/configure/configure_test.go:TestRenderRefuses (python switch)` (the Python switches FIXER, ASSIGNER, and CI_APPROVER are refused with a pointer to DISABLE_AGENTS: an agent runs when a grant names it) |
| `test_assigner_is_off_by_default_and_on_enables_it` | covered | `engine/deploy/configure/configure_test.go:TestRenderRefuses (python switch)` (the Python switches FIXER, ASSIGNER, and CI_APPROVER are refused with a pointer to DISABLE_AGENTS: an agent runs when a grant names it) |
| `test_bad_assigner_value_fails` | covered | `engine/deploy/configure/configure_test.go:TestRenderRefuses (python switch)` (the Python switches FIXER, ASSIGNER, and CI_APPROVER are refused with a pointer to DISABLE_AGENTS: an agent runs when a grant names it) |
| `test_ci_approver_is_off_by_default_and_on_enables_it` | covered | `engine/deploy/configure/configure_test.go:TestRenderValues` (CI_APPROVER_MODE; the Python switches FIXER, ASSIGNER, and CI_APPROVER are refused with a pointer to DISABLE_AGENTS: an agent runs when a grant names it) |
| `test_ci_approver_auto_enables_it_in_auto_mode` | covered | `engine/deploy/configure/configure_test.go:TestRenderValues` (CI_APPROVER_MODE=auto) |
| `test_bad_ci_approver_value_fails` | covered | `engine/deploy/configure/configure_test.go:TestRenderValues` (bad approver mode) |
| `test_bad_fixer_value_fails` | covered | `engine/deploy/configure/configure_test.go:TestRenderRefuses (python switch)` (the Python switches FIXER, ASSIGNER, and CI_APPROVER are refused with a pointer to DISABLE_AGENTS: an agent runs when a grant names it) |

## test_deploy_transcript.py

4 tests: 0 covered, 4 dropped, 0 open.

| Python test | Status | Covered by, or why |
|---|---|---|
| `test_cats_the_run_transcript_in_the_controller` | dropped | deploy/transcript.sh is the Python deploy's, which stays until the Python controller is deleted; a Go run's transcript is runs/<id>/transcript.jsonl on jingles-engine-data |
| `test_namespace_from_env_file_or_variable` | dropped | deploy/transcript.sh is the Python deploy's, which stays until the Python controller is deleted; a Go run's transcript is runs/<id>/transcript.jsonl on jingles-engine-data |
| `test_rejects_a_non_numeric_run_id` | dropped | deploy/transcript.sh is the Python deploy's, which stays until the Python controller is deleted; a Go run's transcript is runs/<id>/transcript.jsonl on jingles-engine-data |
| `test_needs_exactly_one_argument` | dropped | deploy/transcript.sh is the Python deploy's, which stays until the Python controller is deleted; a Go run's transcript is runs/<id>/transcript.jsonl on jingles-engine-data |

## test_e2e.py

1 tests: 1 covered, 0 dropped, 0 open.

| Python test | Status | Covered by, or why |
|---|---|---|
| `test_team_request_to_submitted_pending_review` | covered | `engine/internal/e2e/scenarios_test.go:TestMyPRLoop` (the whole loop in one process; team requests in engine/internal/adapter/github/client/snapshot_test.go:TestReviewRequests, a submitted pending review in engine/internal/adapter/github/review/review_test.go:TestSubmittedPendingReviewIsPostedWithFeedback) |

## test_fixing.py

16 tests: 15 covered, 1 dropped, 0 open.

| Python test | Status | Covered by, or why |
|---|---|---|
| `test_pushes_the_fixers_commits_and_replies_once` | covered | `engine/internal/adapter/github/push/push_test.go:TestFastForwardIsPushed` (replies once: proxy_test.go:TestSameBodyTwice; together: e2e/scenarios_test.go:TestMyPRLoop) |
| `test_merge_of_the_base_branch_is_pushed` | covered | `engine/internal/adapter/github/push/push_test.go:TestMergeOfTheBaseBranchIsPushed` |
| `test_head_moved_during_the_run_is_not_pushed_or_alerted` | covered | `engine/internal/adapter/github/push/push_test.go:TestPushIsRefused (head moved)` (a 409 the fixer sees, no alert) |
| `test_non_fast_forward_push_is_refused` | covered | `engine/internal/adapter/github/push/push_test.go:TestPushIsRefused (non-fast-forward)` |
| `test_fork_branch_is_refused` | covered | `engine/internal/adapter/github/push/push_test.go:TestPushIsRefused (fork)` |
| `test_commit_not_matching_the_bundle_is_refused` | covered | `engine/internal/adapter/github/push/push_test.go:TestPushIsRefused (bundle does not end at the commit)` |
| `test_rewritten_history_is_refused` | covered | `engine/internal/adapter/github/push/push_test.go:TestPushIsRefused (rewritten history)` |
| `test_continue_without_any_change_becomes_blocked` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (a hand-off that changed nothing ends stuck)` |
| `test_rerun_requested_without_a_push` | covered | `engine/internal/adapter/github/scopetest/scopes_test.go:TestScopeOnce` |
| `test_rerun_disabled_by_config` | covered | `engine/internal/adapter/github/scopetest/scopes_test.go:TestScopeOnce` (fixer.rerun_flaky_once off) |
| `test_closed_pr_is_left_alone` | covered | `engine/internal/adapter/github/push/push_test.go:TestPushIsRefused (PR closed)` (a closed subject's queued run is canceled: engine/runs.go start) |
| `test_failed_or_reviewer_runs_are_untouched` | dropped | there is no fix to apply after a run; a failed run's calls are already in the audit log |
| `test_write_ci_logs` | covered | `engine/internal/adapter/github/ghapi/proxy_test.go:TestReads` (the fixer reads job logs through actions.logs.read, the last 64 KiB, as it needs them) |
| `test_commit_with_a_tool_trailer_is_not_pushed` | covered | `engine/internal/adapter/github/push/push_test.go:TestPushIsRefused (tool trailer)` |
| `test_base_branch_commits_are_not_checked` | covered | `engine/internal/adapter/github/push/push_test.go:TestMergeOfTheBaseBranchIsPushed` (a base commit with a tool trailer is pushed) |
| `test_commit_policy` | covered | `engine/internal/adapter/github/push/push_test.go:TestTrailerProblems` |

## test_handoff.py

6 tests: 6 covered, 0 dropped, 0 open.

| Python test | Status | Covered by, or why |
|---|---|---|
| `test_a_ready_self_review_marks_the_draft_ready_and_requests_reviewers` | covered | `tests/agents/test_handoff_script.py::test_a_ready_draft_is_marked_ready_and_people_are_requested` (skipping who GitHub refuses: test_someone_github_refuses_is_skipped_and_the_issue_author_fills_in; the engine side: engine/internal/adapter/github/enginetest/scripts_test.go:TestShippedScriptAgents (a READY of the implementer's draft hands it off)) |
| `test_the_issue_author_fills_in_when_the_mirror_finds_nobody` | covered | `tests/agents/test_handoff_script.py::test_someone_github_refuses_is_skipped_and_the_issue_author_fills_in` |
| `test_it_waits_for_a_ready_self_review_of_the_head_with_green_ci` | covered | `tests/agents/test_handoff_script.py::test_it_waits_for_green_ci_and_no_conflict` (the READY of this head and the draft rules: pr-handoff.md's ready trigger, tests/agents/test_handoff_script.py::test_only_the_implementers_draft_is_handed_off) |
| `test_the_undraft_after_a_hand_off_is_not_a_new_review_or_a_ready_ping` | covered | `engine/internal/adapter/github/enginetest/scripts_test.go:TestShippedScriptAgents (a READY of the implementer's draft hands it off)` |
| `test_the_ready_ping_is_left_to_the_hand_off` | covered | `engine/internal/adapter/github/enginetest/scripts_test.go:TestShippedScriptAgents (a READY of the implementer's draft hands it off)` (the implementer's draft gets no ready ping, by pr-reviewer.md's READY if:; my other PRs, drafts included, still do) |
| `test_reviewer_candidates_are_codeowners_then_line_authors` | covered | `tests/agents/test_handoff_script.py::test_a_ready_draft_is_marked_ready_and_people_are_requested` |

## test_image.py

4 tests: 4 covered, 0 dropped, 0 open.

| Python test | Status | Covered by, or why |
|---|---|---|
| `test_worktree_copy_into_an_unowned_mount_root` | covered | `engine/internal/sandbox/image_test.go:TestImageCopiesIntoAnUnownedMountRoot` (gated on JINGLES_IMAGE_TEST) |
| `test_worktree_copy_fails_on_an_unreadable_entry` | covered | `engine/internal/sandbox/image_test.go:TestImageCopyFailsOnAnUnreadableEntry` (gated on JINGLES_IMAGE_TEST) |
| `test_deps_prefetch_with_real_npm_and_go` | covered | `engine/internal/sandbox/image_test.go:TestImageDepsPrefetchWithRealNpmAndGo` (gated on JINGLES_IMAGE_TEST) |
| `test_mirror_clone_of_a_large_repo_stays_small` | covered | `engine/internal/adapter/github/mirror/image_test.go:TestImageMirrorCloneOfALargeRepoStaysSmall` (gated on JINGLES_IMAGE_TEST) |

## test_issues.py

33 tests: 28 covered, 4 dropped, 1 open.

| Python test | Status | Covered by, or why |
|---|---|---|
| `test_parse_triage_accepts_a_full_decision` | dropped | $TRIAGE_OUT and $IMPL_OUT go; the issue agents call GitHub through api-proxy, whose scopes keep the rules |
| `test_parse_triage_refuses_bad_decisions` | dropped | $TRIAGE_OUT and $IMPL_OUT go; the issue agents call GitHub through api-proxy, whose scopes keep the rules |
| `test_parse_impl` | dropped | $TRIAGE_OUT and $IMPL_OUT go; the issue agents call GitHub through api-proxy, whose scopes keep the rules |
| `test_first_poll_backfills_open_issues_without_fetching_them` | covered | `engine/internal/adapter/github/enginetest/shipped_test.go:TestShippedAgentScenarios (an issue is reviewed at first sight and wakes on edits, losing its owner, and a reopen)` (first_sight is issues.backfill; the engine snapshots each issue, closed ones get a baseline only) |
| `test_backfill_never_counts_reopens_from_before_jingles_watched` | open | scope stale counts every person's reopen on the timeline, including those from before Jingles watched the issue, so it may refuse a close today's Python makes; stricter, never looser |
| `test_without_backfill_old_issues_wait_for_a_change` | covered | `engine/internal/adapter/github/enginetest/shipped_test.go:TestShippedAgentScenarios (without backfill an issue waits for a change)` |
| `test_new_issue_and_human_comments_start_the_reviewer_but_jingles_comments_dont` | covered | `engine/internal/adapter/github/enginetest/shipped_test.go:TestShippedAgentScenarios (an issue is reviewed at first sight and wakes on edits, losing its owner, and a reopen)` (without backfill too, by watched_since: (without backfill a new issue is still reviewed); marked comments are not human activity: github/snapshot_test.go:TestIssueSnapshot) |
| `test_edits_and_reopens_by_people_start_the_reviewer` | covered | `engine/internal/adapter/github/enginetest/shipped_test.go:TestShippedAgentScenarios (an issue is reviewed at first sight and wakes on edits, losing its owner, and a reopen)` |
| `test_a_comment_on_an_issue_jingles_closed_starts_the_reviewer` | covered | `engine/internal/adapter/github/enginetest/shipped_test.go:TestShippedAgentScenarios (a comment on an issue I closed in the last 14 days brings the reviewer back)` |
| `test_assigning_me_starts_the_implementer_once` | covered | `engine/internal/adapter/github/enginetest/shipped_test.go:TestShippedAgentScenarios (the implementer starts when I'm assigned and comes back for an answer)` |
| `test_an_old_assignment_doesnt_start_the_implementer` | covered | `engine/internal/adapter/github/enginetest/shipped_test.go:TestShippedAgentScenarios (the implementer starts when I'm assigned and comes back for an answer)` (the assigned trigger compares with the baseline, so an assignment from before first sight starts nothing) |
| `test_an_answer_to_the_implementers_question_brings_it_back` | covered | `engine/internal/adapter/github/enginetest/shipped_test.go:TestShippedAgentScenarios (the implementer starts when I'm assigned and comes back for an answer)` |
| `test_a_thumbs_up_on_the_ask_assigns_them_without_a_run` | covered | `engine/internal/e2e/scenarios_test.go:TestIssueReviewerAsksThenAssigns` (the thumbs-up releases the held ask into a run that assigns them (scope consented), rather than the controller assigning) |
| `test_a_declined_or_unanswered_ask_brings_the_reviewer_back` | covered | `engine/internal/adapter/github/enginetest/shipped_test.go:TestShippedAgentScenarios (an unanswered ask lapses after the timeout, not at dormancy)` (a thumbs-down: (a thumbs-down on an ask releases it)) |
| `test_context_says_what_jingles_did_and_skips_runs_no_longer_needed` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (the run context has the grant, posting mode, last head, and a crashed run's calls)` (what Jingles did is on the issue as marked comments the agent reads) |
| `test_close_posts_the_evidence_then_closes` | covered | `engine/internal/adapter/github/scopetest/scopes_test.go:TestScopeStale` (the close needs this run's comment first) |
| `test_a_duplicate_closes_as_not_planned` | covered | `engine/internal/adapter/github/scopetest/scopes_test.go:TestScopeStale` (not planned) |
| `test_a_decision_on_an_issue_that_moved_is_dropped_and_rerun` | dropped | the agent acts during its run on the issue as it is, and a change during the run queues the next run (engine/internal/adapter/github/enginetest/scenarios_test.go: one active run per subject, queued once) |
| `test_decisions_breaking_the_rules_fail_the_run` | covered | `engine/internal/adapter/github/scopetest/scopes_test.go:TestScopeFewMentions` (each rule is a scope that refuses the call, which the agent sees) |
| `test_ask_then_assign_on_their_reply` | covered | `engine/internal/adapter/github/scopetest/scopes_test.go:TestScopeConsented` (a reply from them, judged a yes) |
| `test_someone_elses_comment_isnt_consent` | covered | `engine/internal/adapter/github/scopetest/scopes_test.go:TestScopeConsented` |
| `test_assigning_me_needs_an_unowned_issue` | covered | `engine/internal/adapter/github/scopetest/scopes_test.go:TestScopeUnowned` |
| `test_jingles_never_closes_an_issue_people_reopened_twice` | covered | `engine/internal/adapter/github/scopetest/scopes_test.go:TestScopeStale` (reopened twice; Jingles' own reopens do not count) |
| `test_a_reopen_request_reopens_what_jingles_closed` | covered | `engine/internal/adapter/github/scopetest/scopes_test.go:TestScopeJinglesClosed` (the trigger: engine/internal/adapter/github/enginetest/shipped_test.go:TestShippedAgentScenarios (a comment on an issue I closed in the last 14 days brings the reviewer back)) |
| `test_implementer_pushes_a_new_branch_and_opens_a_draft_pr` | covered | `engine/internal/e2e/scenarios_test.go:TestImplementerOpensADraft` |
| `test_implementer_never_overwrites_a_branch_or_breaks_trailer_policy` | covered | `engine/internal/adapter/github/push/push_test.go:TestCreateRefIsRefused` (branch exists, trailer policy) |
| `test_implementer_publishes_nothing_once_im_unassigned` | covered | `engine/internal/adapter/github/scopetest/scopes_test.go:TestScopeIssueDraft` (unassigned since) |
| `test_implementer_question_is_posted_and_blocked_pings_me` | covered | `engine/internal/adapter/github/enginetest/shipped_test.go:TestShippedAgentScenarios (a blocked implementer pings)` (the question: (the implementer starts when I'm assigned and comes back for an answer)) |
| `test_queue_serves_pr_runs_then_issue_updates_then_a_capped_backfill` | covered | `engine/internal/adapter/github/enginetest/lifecycle_test.go:TestRunLifecycle (PR work starts first, then issue changes, then a backfill in half the slots)` |
| `test_an_update_promotes_a_queued_backfill_run` | covered | `engine/internal/adapter/github/enginetest/lifecycle_test.go:TestRunLifecycle (PR work starts first, then issue changes, then a backfill in half the slots)` (a change turns the waiting first-sight run into the change's run) |
| `test_each_reopen_counts_once_even_before_its_run` | covered | `engine/internal/adapter/github/scopetest/scopes_test.go:TestScopeStale` (reopens are counted from the timeline when a close is asked for) |
| `test_asks_on_an_issue_closed_meanwhile_lapse` | covered | `engine/internal/adapter/github/enginetest/shipped_test.go:TestShippedAgentScenarios (an ask on an issue closed meanwhile lapses)` |
| `test_issue_runs_link_to_the_issue` | covered | `engine/internal/adapter/github/enginetest/pings_test.go:TestPingsCarryTheDetail (a failure alert on an issue links the issue)` |

## test_jobs_agent_run.py

18 tests: 18 covered, 0 dropped, 0 open.

| Python test | Status | Covered by, or why |
|---|---|---|
| `test_render_settings` | covered | `engine/internal/runner/settings_test.go:TestRenderSettings` (dontAsk in TestRenderedSettingsNeverBypass) |
| `test_claude_env_holds_no_token` | covered | `engine/internal/runner/agentrun_test.go:TestAgentRunEndToEnd` |
| `test_build_command` | covered | `engine/internal/runner/agentrun_test.go:TestAgentRunEndToEnd` |
| `test_cluster_prompt_is_rendered_from_config` | covered | `engine/internal/runner/result_test.go:TestRenderPrompt` (shipped variables in scopetest/agents_test.go:TestShippedAgents) |
| `test_parse_transcript` | covered | `engine/internal/runner/result_test.go:TestParseResultLine` (and TestLastResultEvent) |
| `test_prepare_worktree_clones_from_a_read_only_mirror` | covered | `engine/internal/runner/worktree_test.go:TestPrepareClonesFromAReadOnlyMirror` |
| `test_prepare_worktree_takes_a_requested_head_github_has_not_caught_up_with` | covered | `engine/internal/runner/worktree_test.go:TestPrepareTakesARequestedHeadGitHubHasNotCaughtUpWith` |
| `test_worktree_symlinks_are_plain_files` | covered | `engine/internal/runner/worktree_test.go:TestWorktreeSymlinksArePlainFiles` |
| `test_jingles_git_accepts_a_prepared_worktree` | covered | `engine/internal/runpod/github/gitro_test.go:TestGitRunsReadOnlySubcommands` |
| `test_write_token_files` | covered | `engine/internal/k8s/launcher_test.go:TestClaudeJobSpec` (the run token is a 0400 Secret mount; the read token stays in api-proxy) |
| `test_main_end_to_end` | covered | `engine/internal/runner/agentrun_test.go:TestAgentRunEndToEnd` (and engine/internal/e2e) |
| `test_main_writes_result_on_failure` | covered | `engine/internal/runner/agentrun_test.go:TestAgentRunFailures` |
| `test_main_writes_result_when_setup_fails` | covered | `engine/internal/runner/agentrun_test.go:TestAgentRunSetupFailures` |
| `test_timeout_kills_claude` | covered | `engine/internal/runner/agentrun_test.go:TestAgentRunTimeoutKillsClaudeAndItsChildren` |
| `test_main_fixer_bundles_its_commits` | covered | `engine/internal/runpod/github/push_test.go:TestPushBundlesTheNewCommits` (jingles-push bundles, not the run's end) |
| `test_main_fixer_without_commits_has_no_bundle` | covered | `engine/internal/runpod/github/push_test.go:TestPushRefusesBeforeCallingTheProxy` |
| `test_issue_runs_check_out_the_default_branch_tip` | covered | `engine/internal/runner/worktree_test.go:TestIssueRunsCheckOutTheDefaultBranchTip` |
| `test_issue_runs_are_prompted_with_the_issue` | covered | `engine/internal/e2e/scenarios_test.go:TestIssueReviewerAsksThenAssigns` (an issue run's task names its issues/ URL; per-kind task text is gone) |

## test_jobs_claude_config.py

13 tests: 9 covered, 4 dropped, 0 open.

| Python test | Status | Covered by, or why |
|---|---|---|
| `test_sync_activates_each_commit_in_its_own_directory` | covered | `engine/internal/k8s/agents_test.go:TestNewestValidSetWins` (hash-named immutable ConfigMaps replace the git sync) |
| `test_switch_is_atomic_for_readers` | dropped | no symlink switch; each run mounts its own immutable ConfigMap (kubelet layout read in agentfile_test.go:TestLoadDirKubeletLayout) |
| `test_invalid_commit_keeps_previous_version_and_alerts_once` | covered | `engine/internal/k8s/agents_test.go:TestNewestValidSetWins` |
| `test_tool_outside_the_allowlist_is_rejected` | covered | `engine/internal/agentfile/agentfile_test.go:TestParseErrors` (unknown tool) |
| `test_validate_accepts_the_repo_config_and_tool_lists` | covered | `engine/internal/adapter/github/scopetest/agents_test.go:TestShippedAgents` |
| `test_validate_rejects_web_tools` | covered | `engine/internal/agentfile/agentfile_test.go:TestParseErrors` |
| `test_validate_rejects_frontmatter_outside_the_allowlist` | covered | `engine/internal/agentfile/agentfile_test.go:TestParseErrors` (hooks, permission mode) |
| `test_validate_rejects_import_lines` | covered | `engine/internal/agentfile/agentfile_test.go:TestParseErrors` (import in body) |
| `test_validate_allows_an_at_sign_inside_a_line` | covered | `engine/internal/adapter/github/scopetest/agents_test.go:TestShippedAgents` (issue-reviewer.md has an inline @<login>) |
| `test_fetch_failure_keeps_last_version_and_alerts_once` | dropped | agents are deployed as ConfigMaps, never fetched from git |
| `test_first_sync_failure_alerts` | dropped | no sync; with no ConfigMap nothing is current (agents_test.go:TestNewestValidSetWins) |
| `test_keeps_last_five_and_pinned_versions` | covered | `engine/internal/k8s/agents_test.go:TestPruneKeepsTheNewestAndPinned` |
| `test_commit_url` | dropped | no config git repo; sets are named by their ConfigMap's hash |

## test_jobs_gh_get.py

10 tests: 10 covered, 0 dropped, 0 open.

| Python test | Status | Covered by, or why |
|---|---|---|
| `test_accepts_read_endpoints_and_sends_get_with_read_token` | covered | `engine/internal/runpod/github/ghget_test.go:TestGhGetSendsAGetWithTheRunToken` (to api-proxy with the run token) |
| `test_refuses_without_the_token_file` | covered | `engine/internal/runpod/github/helpers_test.go:TestProxyClientNeedsTheTokenFile` |
| `test_rejects_everything_else` | covered | `engine/internal/runpod/github/ghget_test.go:TestGhGetRejectsEverythingElse` |
| `test_http_error_exits_1` | covered | `engine/internal/runpod/github/ghget_test.go:TestGhGetHTTPErrorsAndRefusals` |
| `test_issue_runs_read_more_of_the_watched_repos_for_free` | covered | `engine/internal/runpod/github/ghget_test.go:TestGhGetIssueRunsReadMore` |
| `test_searches_not_scoped_to_watched_repos_are_public` | covered | `engine/internal/runpod/github/ghget_test.go:TestGhGetSearchesNotScopedToWatchedReposArePublic` |
| `test_issue_runs_read_public_repos_within_a_budget` | covered | `engine/internal/adapter/github/scopetest/scopes_test.go:TestIssueAgentsReadByNumberAndPublicRepos` (public.read with max 30; proxy_test.go:TestReadsByNumberAndPublicReads) |
| `test_issue_runs_never_read_private_repos` | covered | `engine/internal/adapter/github/ghapi/proxy_test.go:TestReadsByNumberAndPublicReads` (public reads go with the public token, which sees no private repo, and never to a watched repo) |
| `test_pr_agents_keep_the_narrow_list` | covered | `engine/internal/runpod/github/ghget_test.go:TestGhGetPRAgentsKeepTheNarrowList` |
| `test_issue_runs_are_still_refused_other_shapes` | covered | `engine/internal/runpod/github/ghget_test.go:TestGhGetIssueRunsAreStillRefusedOtherShapes` |

## test_jobs_git_ro.py

16 tests: 16 covered, 0 dropped, 0 open.

| Python test | Status | Covered by, or why |
|---|---|---|
| `test_planted_hook_does_not_run` | covered | `engine/internal/runpod/github/gitro_test.go:TestGitPlantedHookDoesNotRun` |
| `test_nested_repo_config_does_not_run` | covered | `engine/internal/runpod/github/gitro_test.go:TestGitNestedRepoConfigDoesNotRun` |
| `test_refuses_unsafe_repo_config` | covered | `engine/internal/runpod/github/gitro_test.go:TestGitRefusesUnsafeRepoConfig` |
| `test_refuses_config_prepare_worktree_does_not_write` | covered | `engine/internal/runpod/github/gitro_test.go:TestGitRefusesConfigPrepareDoesNotWrite` |
| `test_refuses_without_repo` | covered | `engine/internal/runpod/github/gitro_test.go:TestGitRefusesWithoutItsEnv` |
| `test_never_fetches` | covered | `engine/internal/runpod/github/gitro_test.go:TestGitNeverFetches` |
| `test_runs_read_only_subcommands` | covered | `engine/internal/runpod/github/gitro_test.go:TestGitRunsReadOnlySubcommands` |
| `test_ignores_caller_git_env` | covered | `engine/internal/runpod/github/gitro_test.go:TestGitIgnoresCallerGitEnv` |
| `test_build_argv_prepends_safe_options` | covered | `engine/internal/runpod/github/gitro_test.go:TestGitArgvPrependsSafeOptions` |
| `test_rejects_forbidden_options_in_every_position` | covered | `engine/internal/runpod/github/gitro_test.go:TestGitRejectsForbiddenOptionsInEveryPosition` |
| `test_rejects_other_subcommands` | covered | `engine/internal/runpod/github/gitro_test.go:TestGitRejectsOtherSubcommands` |
| `test_blame_revs_file_rejected` | covered | `engine/internal/runpod/github/gitro_test.go:TestGitBlameRevsFileRejected` |
| `test_writes_are_only_for_fixer_and_implementer_runs` | covered | `engine/internal/runpod/github/gitro_test.go:TestGitWritesNeedAWriteCheckout` |
| `test_fixer_commits_as_the_configured_identity` | covered | `engine/internal/runpod/github/gitro_test.go:TestGitCommitsAsTheConfiguredIdentity` |
| `test_fixer_merges_without_an_editor` | covered | `engine/internal/runpod/github/gitro_test.go:TestGitMergesWithoutAnEditor` |
| `test_fixer_write_options_that_read_files_or_run_programs_are_refused` | covered | `engine/internal/runpod/github/gitro_test.go:TestGitWriteOptionsThatReadFilesOrRunProgramsAreRefused` |

## test_jobs_launcher.py

34 tests: 29 covered, 5 dropped, 0 open.

| Python test | Status | Covered by, or why |
|---|---|---|
| `test_job_name_format` | covered | `engine/internal/k8s/launcher_test.go:TestJobName` |
| `test_job_name_truncates_and_sanitizes` | covered | `engine/internal/k8s/launcher_test.go:TestJobName` |
| `test_build_agent_job_spec` | covered | `engine/internal/k8s/launcher_test.go:TestClaudeJobSpec` |
| `test_agent_job_mounts_only_its_paths` | covered | `engine/internal/k8s/launcher_test.go:TestPVCMountStaysUnderTheDataDir` (the pod's mounts: launcher_test.go:TestClaudeJobSpec) |
| `test_litellm_key_is_only_in_the_proxy_sidecar` | covered | `engine/internal/k8s/launcher_test.go:TestLiteLLMKeyIsOnlyInTheSidecar` |
| `test_enqueue_dedupes_queued_same_kind` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (one active run per subject, queued once)` |
| `test_start_ready_respects_per_pr_lock_and_cap` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (one active run per subject, queued once)` |
| `test_pause_blocks_starting_not_enqueuing` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (pause stops new runs, not queueing)` |
| `test_spend_never_blocks_a_launch` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (the global cap)` (there is no spend cap: only the count of active runs limits starts) |
| `test_create_failure_keeps_run_queued` | covered | `engine/internal/adapter/github/enginetest/lifecycle_test.go:TestRunLifecycle (a refused launch keeps the run queued, with an alert)` (a cluster-wide error stops the pass: (a cluster-wide launch error stops the pass); one run's own error skips it, then fails it: (a launch error of one run skips it with backoff, then fails it)) |
| `test_mirror_synced_before_start_and_failure_keeps_queued` | covered | `engine/internal/adapter/github/enginetest/lifecycle_test.go:TestRunLifecycle (the mirror syncs before a checkout run, and a failed sync keeps it queued)` |
| `test_run_pins_config_at_creation_and_keeps_it_across_syncs` | covered | `engine/internal/adapter/github/enginetest/lifecycle_test.go:TestRunLifecycle (a queued run keeps the agents ConfigMap it pinned)` |
| `test_run_waits_for_the_first_config_then_pins_at_start` | covered | `engine/internal/k8s/agents_test.go:TestNewestValidSetWins` (the controller loads the agents ConfigMaps before its first Step (cmd/jingles-controller: sets.Start), so no run is queued before a set exists) |
| `test_run_whose_version_is_gone_repins_current` | covered | `engine/internal/adapter/github/enginetest/lifecycle_test.go:TestRunLifecycle (a run whose ConfigMap is gone repins the current)` |
| `test_collect_reads_result_and_stores_draft` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (a missing or unknown result line fails the run with an alert)` (the result is result.json; reviews go up during the run through review delivery: review_test.go:TestAutoPostsTheReviewAsSent); the cache and worktree removal (#39): `engine/internal/k8s/launcher_test.go:TestCleanupRemovesTheSecretCacheAndWorktree` |
| `test_remove_run_cache_never_chmods_through_a_symlink` | covered | `engine/internal/k8s/launcher_test.go:TestRemoveRunCacheNeverChmodsThroughASymlink` |
| `test_invalid_review_fails_the_run` | dropped | $REVIEW_OUT and $FIX_OUT go; the agent calls GitHub through api-proxy (Part 4), so there is no output to validate or apply after the run; api-proxy refuses a malformed review as the agent sends it (proxy_test.go:TestReviewDeliveryMarksEveryBody) |
| `test_auto_mode_posts_validated_review` | covered | `engine/internal/adapter/github/review/review_test.go:TestAutoPostsTheReviewAsSent` |
| `test_manual_mode_creates_my_pending_review` | covered | `engine/internal/adapter/github/review/review_test.go:TestManualCreatesMyPendingReview` |
| `test_failed_requests_still_release_and_deliver_the_draft` | covered | `engine/internal/adapter/github/review/review_test.go:TestUnknownOutcomeThatCannotBeLookedUpIsSettledLater` (a review whose call fails waits and is retried) |
| `test_without_github_the_draft_waits_for_the_poller` | covered | `engine/internal/adapter/github/review/review_test.go:TestUnknownOutcomeThatCannotBeLookedUpIsSettledLater` |
| `test_auto_post_failure_leaves_draft_pending_and_alerts` | covered | `engine/internal/adapter/github/review/review_test.go:TestRefusedReviewIsReportedAndAlertedOnce` |
| `test_collect_missing_result_is_failure_and_alerts_on_repeats` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (a missing or unknown result line fails the run with an alert)` |
| `test_on_finished_may_enqueue` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (a reviewer CONTINUE hands to the fixer only on my PRs)` (a finished run's end queues the next agent) |
| `test_reconcile_after_restart` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (startup adopts or finishes runs a crash left)` (an end a crash cut short: lifecycle_test.go:TestRunLifecycle (startup carries out an end a crash cut short, and only that)); stale caches and worktrees (#39): `engine/internal/k8s/launcher_test.go:TestReconcileAfterRestart` |
| `test_missing_cost_alerts_once_per_day` | covered | `engine/internal/adapter/github/enginetest/lifecycle_test.go:TestRunLifecycle (a claude run without a cost alerts once a day)` |
| `test_on_finished_runs_without_the_queue_lock` | dropped | Python's launcher and poller threads could deadlock; one goroutine runs the engine's Step |
| `test_fixer_run_gets_ci_logs_and_its_fix_applied_before_on_finished` | covered | `engine/internal/e2e/scenarios_test.go:TestMyPRLoop` (the fixer reads CI logs through actions.logs.read (proxy_test.go:TestReads) and pushes and replies during its run, so all of it lands before its end is acted on) |
| `test_invalid_fix_json_fails_the_run_unapplied` | dropped | $REVIEW_OUT and $FIX_OUT go; the agent calls GitHub through api-proxy (Part 4), so there is no output to validate or apply after the run |
| `test_apply_crash_leaves_fix_pending_for_the_next_startup` | covered | `engine/internal/adapter/github/ghapi/proxy_test.go:TestReconcile` (calls a crash left unknown are settled by marker at startup; a rerun gets them as Earlier: scenarios_test.go (the run context has the grant, posting mode, last head, and a crashed run's calls)) |
| `test_reviewer_run_never_reaches_apply_fix` | dropped | $REVIEW_OUT and $FIX_OUT go; the agent calls GitHub through api-proxy (Part 4), so there is no output to validate or apply after the run |
| `test_reviewer_run_gets_its_review_context` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (the run context has the grant, posting mode, last head, and a crashed run's calls)` (last_version and feedback replace review-context.json) |
| `test_review_with_nothing_to_post_makes_no_draft` | dropped | $REVIEW_OUT and $FIX_OUT go; the agent calls GitHub through api-proxy (Part 4), so there is no output to validate or apply after the run; an agent with nothing to say posts nothing |
| `test_resolve_alone_is_carried_out_and_failures_alert` | covered | `engine/internal/adapter/github/scopetest/scopes_test.go:TestScopeOwn` (resolves go through api-proxy during the run; e2e: TestMyPRLoop) |

## test_jobs_llm_proxy.py

7 tests: 7 covered, 0 dropped, 0 open.

| Python test | Status | Covered by, or why |
|---|---|---|
| `test_forwards_the_messages_paths_with_its_own_key` | covered | `engine/internal/runner/llmproxy_test.go:TestLLMProxyForwardsTheMessagesPathsWithItsOwnKey` |
| `test_refuses_everything_else` | covered | `engine/internal/runner/llmproxy_test.go:TestLLMProxyRefusesEverythingElse` |
| `test_refuses_oversize_and_unsized_bodies` | covered | `engine/internal/runner/llmproxy_test.go:TestLLMProxyRefusesOversizeAndUnsizedBodies` |
| `test_streams_sse_as_it_arrives` | covered | `engine/internal/runner/llmproxy_test.go:TestLLMProxyStreamsSSEAsItArrives` |
| `test_upstream_failure_is_a_502` | covered | `engine/internal/runner/llmproxy_test.go:TestLLMProxyUpstreamFailureIsA502` |
| `test_main_requires_the_key_and_upstream` | covered | `engine/internal/runner/llmproxy_test.go:TestLLMProxyMainRequiresTheKeyAndUpstream` |
| `test_main_exits_cleanly_on_sigterm` | covered | `engine/internal/runner/llmproxy_test.go:TestLLMProxyMainExitsCleanlyWhenStopped` |

## test_jobs_mirror.py

6 tests: 6 covered, 0 dropped, 0 open.

| Python test | Status | Covered by, or why |
|---|---|---|
| `test_clones_on_first_use_and_after_a_partial_clone` | covered | `engine/internal/adapter/github/mirror/mirror_test.go:TestSyncClonesThenFetches` |
| `test_fetches_an_existing_mirror` | covered | `engine/internal/adapter/github/mirror/mirror_test.go:TestSyncClonesThenFetches` |
| `test_git_runs_with_low_memory_settings_under_a_cap` | covered | `engine/internal/adapter/github/mirror/mirror_test.go:TestGitRunsWithLowMemorySettingsUnderACap` |
| `test_the_cap_turns_a_runaway_child_into_a_failure` | covered | `engine/internal/adapter/github/mirror/mirror_test.go:TestCapTurnsARunawayChildIntoAFailure` |
| `test_the_cap_wrapper_passes_arguments_through` | covered | `engine/internal/adapter/github/mirror/mirror_test.go:TestCapWrapperPassesArgumentsThrough` |
| `test_git_gets_the_token_under_the_cap` | covered | `engine/internal/adapter/github/mirror/mirror_test.go:TestGitGetsTheTokenUnderTheCap` |

## test_jobs_permissions.py

8 tests: 8 covered, 0 dropped, 0 open.

| Python test | Status | Covered by, or why |
|---|---|---|
| `test_allow_is_exactly_the_wrappers_and_scoped_paths` | covered | `engine/internal/runner/settings_test.go:TestAllowIsExactlyTheHelpersAndScopedPaths` |
| `test_deny_covers_raw_tools_and_sensitive_paths` | covered | `engine/internal/runner/settings_test.go:TestDenyCoversRawToolsAndSensitivePaths` |
| `test_no_raw_allow` | covered | `engine/internal/runner/settings_test.go:TestNoRawAllow` |
| `test_only_file_the_agent_may_write_is_its_review` | covered | `engine/internal/runner/settings_test.go:TestWriteOnlyToTheRunDirAndEditOnlyWithAWriteCheckout` (the review file became the run dir) |
| `test_fixer_may_write_its_worktree_and_fix_file_but_never_git` | covered | `engine/internal/runner/settings_test.go:TestGitDirIsNeverEditable` |
| `test_rendered_settings_never_bypass` | covered | `engine/internal/runner/settings_test.go:TestRenderedSettingsNeverBypass` |
| `test_allowed_tools_are_the_allow_rules_tools` | covered | `engine/internal/agentfile/agentfile_test.go:TestParseErrors` (only the tool table's tools load) |
| `test_issue_agents_write_only_their_own_files` | covered | `engine/internal/runner/settings_test.go:TestWriteOnlyToTheRunDirAndEditOnlyWithAWriteCheckout` (per checkout, not per kind) |

## test_jobs_sandbox.py

27 tests: 27 covered, 0 dropped, 0 open.

| Python test | Status | Covered by, or why |
|---|---|---|
| `test_sandbox_job_spec_is_locked_down` | covered | `engine/internal/sandbox/jobs_test.go:TestSandboxJobSpecIsLockedDown` |
| `test_sandbox_copies_worktree_and_node_modules_read_only` | covered | `engine/internal/sandbox/jobs_test.go:TestSandboxCopiesWorktreeAndNodeModulesReadOnly` |
| `test_deps_job_spec` | covered | `engine/internal/sandbox/jobs_test.go:TestDepsJobSpec` |
| `test_deps_script_refuses_lockfiles_with_non_registry_sources` | covered | `engine/internal/sandbox/jobs_test.go:TestDepsScriptRefusesLockfilesWithNonRegistrySources` |
| `test_npm_lock_refuses_a_bad_shrinkwrap_beside_a_clean_package_lock` | covered | `engine/internal/sandbox/npmlock_test.go:TestNpmLockRefusesABadShrinkwrapBesideACleanPackageLock` |
| `test_npm_lock_dir_problem` | covered | `engine/internal/sandbox/npmlock_test.go:TestDirProblem` |
| `test_npm_lock_refuses_a_dangling_lockfile_symlink` | covered | `engine/internal/sandbox/npmlock_test.go:TestNpmLockRefusesADanglingLockfileSymlink` |
| `test_copy_script_merges_node_modules_from_the_run_cache` | covered | `engine/internal/sandbox/jobs_test.go:TestCopyScriptMergesNodeModulesFromTheRunCache` |
| `test_copy_script_fails_when_an_entry_cannot_be_copied` | covered | `engine/internal/sandbox/jobs_test.go:TestCopyScriptFailsWhenAnEntryCannotBeCopied` |
| `test_copy_script_leaves_the_destination_root_alone` | covered | `engine/internal/sandbox/jobs_test.go:TestCopyScriptLeavesTheDestinationRootAlone` |
| `test_npm_lock_problem` | covered | `engine/internal/sandbox/npmlock_test.go:TestLockProblem` |
| `test_run_deps_passes_notes_on` | covered | `engine/internal/sandbox/server_test.go:TestDepsNotesAndFailuresReachTheAgent` |
| `test_pull_policy_trusts_only_immutable_images` | covered | `engine/internal/k8s/launcher_test.go:TestPullPolicyTrustsOnlyImmutableImages` |
| `test_resolve_cwd_rejects_escapes` | covered | `engine/internal/sandbox/jobs_test.go:TestResolveCwd` |
| `test_resolve_cwd_allows_inside` | covered | `engine/internal/sandbox/jobs_test.go:TestResolveCwd` |
| `test_exec_runs_job_and_returns_output` | covered | `engine/internal/sandbox/server_test.go:TestExecRunsAJobAndReturnsItsOutput` |
| `test_deps_job_runs_once_per_run` | covered | `engine/internal/sandbox/server_test.go:TestDepsJobRunsOncePerRun` |
| `test_deps_failure_is_reported_and_sandbox_still_runs` | covered | `engine/internal/sandbox/server_test.go:TestDepsNotesAndFailuresReachTheAgent` |
| `test_exec_timeout` | covered | `engine/internal/sandbox/server_test.go:TestExecTimeout` |
| `test_exec_truncates_output` | covered | `engine/internal/sandbox/server_test.go:TestExecTruncatesOutput` |
| `test_exec_rejects_bad_token_and_finished_runs` | covered | `engine/internal/sandbox/server_test.go:TestExecRefusals` |
| `test_exec_rejects_cwd_escape` | covered | `engine/internal/sandbox/server_test.go:TestExecRefusals` |
| `test_sandbox_run_end_to_end` | covered | `engine/internal/runner/sandbox_test.go:TestSandboxRunSendsTheRequestAndPassesTheExitOn` |
| `test_sandbox_run_http_error_exits_125` | covered | `engine/internal/runner/sandbox_test.go:TestSandboxRunErrors` |
| `test_sandbox_run_needs_the_token_file` | covered | `engine/internal/runner/sandbox_test.go:TestSandboxRunErrors` |
| `test_sandbox_run_outside_worktree` | covered | `engine/internal/runner/sandbox_test.go:TestSandboxRunErrors` |
| `test_request_exec_transport_error` | covered | `engine/internal/runner/sandbox_test.go:TestSandboxRunBadAnswers` |

## test_posting.py

21 tests: 21 covered, 0 dropped, 0 open.

| Python test | Status | Covered by, or why |
|---|---|---|
| `test_marker_is_per_draft` | covered | `engine/internal/adapter/github/ghapi/proxy_test.go:TestMarkers` (a marker per call: agent, run, call, sha) |
| `test_body_never_carries_agent_marker_text` | covered | `engine/internal/adapter/github/ghapi/proxy_test.go:TestMarkers` (HTML comments stripped, then one marker) |
| `test_nested_comment_fragments_never_recombine_into_a_marker` | covered | `engine/internal/adapter/github/markers/marker_test.go:TestStripComments` |
| `test_inline_comment_markers_are_stripped` | covered | `engine/internal/adapter/github/ghapi/proxy_test.go:TestReviewDeliveryMarksEveryBody` (comments[].body too, in both modes) |
| `test_manual_creates_a_pending_review_and_stores_its_id` | covered | `engine/internal/adapter/github/review/review_test.go:TestManualCreatesMyPendingReview` |
| `test_an_older_agent_pending_review_is_deleted_and_superseded` | covered | `engine/internal/adapter/github/review/review_test.go:TestAnOlderAgentPendingReviewIsReplaced` |
| `test_an_orphan_marked_pending_review_is_deleted` | covered | `engine/internal/adapter/github/review/review_test.go:TestAnOlderAgentPendingReviewIsReplaced` (a marked pending review is the agent's, whatever made it) |
| `test_my_own_pending_review_is_never_touched` | covered | `engine/internal/adapter/github/review/review_test.go:TestMyOwnPendingReviewIsNeverTouched` |
| `test_unknown_create_outcome_is_adopted_not_duplicated` | covered | `engine/internal/adapter/github/review/review_test.go:TestUnknownOutcomeIsSettledByMarker` |
| `test_a_refused_review_is_rejected_not_retried` | covered | `engine/internal/adapter/github/review/review_test.go:TestRefusedReviewIsReportedAndAlertedOnce` |
| `test_submitted_pending_review_is_posted_with_feedback` | covered | `engine/internal/adapter/github/review/review_test.go:TestSubmittedPendingReviewIsPostedWithFeedback` |
| `test_deleted_pending_review_is_discarded` | covered | `engine/internal/adapter/github/review/review_test.go:TestDeletedPendingReviewIsDiscarded` |
| `test_drafts_of_closed_prs_are_discarded` | covered | `engine/internal/adapter/github/review/review_test.go:TestDraftsOfClosedPRsAreDiscarded` (the PR's state comes from the watch's snapshot when there is one: TestTickReadsTheStoredSnapshot) |
| `test_comment_feedback_matches_by_position_when_there_is_no_line` | covered | `engine/internal/adapter/github/review/review_test.go:TestFeedbackMatchesByPositionWithoutALine` |
| `test_find_review_ignores_a_marker_that_is_not_the_final_line` | covered | `engine/internal/adapter/github/client/marked_test.go:TestFindMarked` |
| `test_post_records_url_and_sent_body` | covered | `engine/internal/adapter/github/review/review_test.go:TestAutoPostsTheReviewAsSent` (the audit keeps the URL and body: proxy_test.go:TestMarkers) |
| `test_failed_post_is_rejected_or_released` | covered | `engine/internal/adapter/github/review/review_test.go:TestRefusedReviewIsReportedAndAlertedOnce` (a 5xx is unknown and settled: TestUnknownOutcomeIsSettledByMarker) |
| `test_timeout_after_github_created_the_review_counts_as_posted` | covered | `engine/internal/adapter/github/review/review_test.go:TestUnknownOutcomeIsSettledByMarker` |
| `test_timeout_before_create_releases_and_the_next_poll_retries` | covered | `engine/internal/adapter/github/review/review_test.go:TestUnknownOutcomeIsSettledByMarker` (not found by marker: it did not land) |
| `test_unknown_outcome_and_failed_lookup_keeps_the_claim` | covered | `engine/internal/adapter/github/review/review_test.go:TestUnknownOutcomeThatCannotBeLookedUpIsSettledLater` |
| `test_reconcile_after_crash_between_claim_and_record` | covered | `engine/internal/adapter/github/review/review_test.go:TestReconcileAfterACrashBetweenSendAndRecord` (and TestReconcileLeavesWhatGitHubCannotAnswer) |

## test_reviewing.py

25 tests: 23 covered, 2 dropped, 0 open.

| Python test | Status | Covered by, or why |
|---|---|---|
| `test_context_has_the_last_reviewed_sha_and_jingles_threads` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (the run context has the grant, posting mode, last head, and a crashed run's calls)` (Jingles' threads: the reviewer reads them (pr.threads.read) and recognizes markers) |
| `test_context_without_github_or_reviews` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (first sight of a head with a marked review gives a baseline)` (no marked review: last_version is empty) |
| `test_resolves_only_open_jingles_threads` | covered | `engine/internal/adapter/github/scopetest/scopes_test.go:TestScopeOwn` (a Jingles thread only) |
| `test_requests_are_dropped_once_the_pr_moved` | covered | `engine/internal/adapter/github/scopetest/scopes_test.go:TestScopeOwn` (the head moved; reactions: TestScopeReactable) |
| `test_manual_mode_resolves_nothing` | covered | `engine/internal/adapter/github/ghapi/proxy_test.go:TestManualMode` (every action but a review is refused) |
| `test_reacts_only_where_allowed` | covered | `engine/internal/adapter/github/scopetest/scopes_test.go:TestScopeReactable` |
| `test_a_token_without_issues_write_skips_comment_reactions` | dropped | the write token covers Issues write (deploy README, section 2); a reaction GitHub refuses is a refusal the agent sees |
| `test_acknowledges_a_request_for_another_look_once_while_held` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (PTAL gets eyes once while held)` |
| `test_no_acknowledgment_unless_held_in_auto_mode` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (manual mode skips acks)` |
| `test_ready_review_posts_as_the_approval` | covered | `engine/internal/e2e/scenarios_test.go:TestOthersPRApproved` (the reviewer posts APPROVE bound to its head; scope when-green: engine/internal/adapter/github/scopetest/scopes_test.go:TestScopeWhenGreen) |
| `test_resolving_the_last_open_thread_allows_the_approval` | covered | `engine/internal/adapter/github/ghapi/scope_test.go:TestScopeWhenGreen` (this run's resolves have happened before the approval's scope reads the threads) |
| `test_anything_short_of_ready_posts_a_comment` | covered | `engine/internal/adapter/github/scopetest/scopes_test.go:TestScopeWhenGreen` (a refused approval; the same review as a comment needs no scope) |
| `test_an_unknown_mergeable_is_read_again_before_approving` | covered | `engine/internal/adapter/github/ghapi/scope_test.go:TestScopeWhenGreen` (retry_while mergeable is UNKNOWN) |
| `test_a_mergeable_still_unknown_after_the_retries_posts_a_comment` | covered | `engine/internal/adapter/github/ghapi/scope_test.go:TestScopeWhenGreen` (still UNKNOWN is no MERGEABLE: refused, and the reviewer comments) |
| `test_a_head_moved_during_the_retries_posts_a_comment` | covered | `engine/internal/adapter/github/ghapi/scope_test.go:TestScopeWhenGreen` (the head moved) |
| `test_a_conflict_isnt_read_again` | covered | `engine/internal/adapter/github/scopetest/scopes_test.go:TestScopeWhenGreen` (a conflict; retry_while only on UNKNOWN) |
| `test_an_ignored_check_doesnt_block_the_approval` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (ignored checks hold nothing)` (when-green's ci fetch leaves out review.ignore_checks too (grants/core.yaml)) |
| `test_an_open_nit_doesnt_block_the_approval` | covered | `engine/internal/adapter/github/scopetest/scopes_test.go:TestScopeWhenGreen` (an open nit) |
| `test_the_poller_never_posts_a_held_draft` | dropped | $REVIEW_OUT and review-context.json go; the reviewer reads and acts through api-proxy during its run; a review is posted when the agent sends it |
| `test_startup_releases_a_draft_a_crash_left_held` | covered | `engine/internal/adapter/github/review/review_test.go:TestReconcileAfterACrashBetweenSendAndRecord` |
| `test_one_approval_per_head` | covered | `engine/internal/adapter/github/scopetest/scopes_test.go:TestScopeWhenGreen` (already approved) |
| `test_retried_approval_of_a_moved_head_goes_up_as_a_comment` | covered | `engine/internal/adapter/github/ghapi/scope_test.go:TestScopeWhenGreen` (the head moved: refused, and the reviewer comments instead) |
| `test_a_newer_head_that_isnt_ready_dismisses_our_approval` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (a non-READY review of a newer head dismisses Jingles' older approvals)` |
| `test_ready_or_closed_keeps_the_approval` | covered | `engine/internal/adapter/github/enginetest/scenarios_test.go:TestScenarios (a non-READY review of a newer head dismisses Jingles' older approvals)` (READY and CLOSED dismiss nothing: only CONTINUE and REJECT declare do: github.dismiss_stale_approvals in pr-reviewer.md) |
| `test_someone_elses_approval_is_never_dismissed` | covered | `engine/internal/adapter/github/scopetest/scopes_test.go:TestScopeOwnApproval` (the hook dismisses only marked reviews: engine/pings.go) |

## test_shared.py

21 tests: 15 covered, 6 dropped, 0 open.

| Python test | Status | Covered by, or why |
|---|---|---|
| `test_example_config_parses` | covered | `engine/internal/adapter/github/loadtest/config_doc_test.go:TestDefaultsAndHelpers` (engine/deploy/settings.yaml renders and loads: deploy/configure/configure_test.go:TestRender) |
| `test_model_aliases` | covered | `engine/internal/adapter/github/loadtest/config_doc_test.go:TestDefaultsAndHelpers` (ModelFor) |
| `test_config_rejects_typos` | covered | `engine/internal/config/config_test.go:TestInvalidConfigs` (unknown top-level key) |
| `test_load_config_from_env` | covered | `engine/internal/runner/proxyclient_test.go:TestMain` (the helpers read $JINGLES_CONFIG; config.Load falls back to it) |
| `test_parse_result_line` | covered | `engine/internal/runner/result_test.go:TestParseResultLine` |
| `test_parse_result_line_rejects_wrong_kind` | covered | `engine/internal/runner/result_test.go:TestParseResultLine` (another keyword or an unknown state is skipped) |
| `test_split_agent_marker` | covered | `engine/internal/adapter/github/markers/marker_test.go:TestTrailingMarker` |
| `test_run_result_round_trip` | covered | `engine/internal/store/store_test.go:TestRuns` (core.RunResult is plain JSON: runner/result.go WriteResult) |
| `test_fake_github_satisfies_interface` | dropped | a check of the Python test fake itself |
| `test_pr_round_trip` | covered | `engine/internal/store/store_test.go:TestSubjects` (the snapshot round trip; snooze is dropped) |
| `test_connect_adds_config_sha_to_an_old_runs_table` | covered | `engine/internal/store/store_test.go:TestMigrations` (the Go store's own migrations; the Python schema's go with it) |
| `test_connect_adds_fix_columns_to_a_v3_runs_table` | dropped | the Python database goes with the Python controller; the Go store has its own tests (engine/internal/store) |
| `test_failed_or_reviewer_runs_have_no_pending_fix` | dropped | the Python database goes with the Python controller; the Go store has its own tests (engine/internal/store); no pending fixes exist |
| `test_run_lifecycle` | covered | `engine/internal/store/store_test.go:TestRuns` |
| `test_schema_6_migration_retires_waiting_on_ci` | dropped | the Python database goes with the Python controller; the Go store has its own tests (engine/internal/store) |
| `test_latest_review_counts_silent_runs_only_if_they_succeeded` | covered | `engine/internal/adapter/github/enginetest/shipped_test.go:TestShippedAgentScenarios (a finished review wakes on a request, not a comment)` (last_version and last_end come from successful runs only (engine/subject.go lastEnd)) |
| `test_parse_review_requests` | dropped | $REVIEW_OUT's resolve and react lists go; the reviewer calls GitHub through api-proxy |
| `test_drafts_supersede` | covered | `engine/internal/adapter/github/review/review_test.go` (drafts as records: `engine/internal/store/records_test.go:TestRecords`) |
| `test_draft_pending_review_lifecycle` | covered | `engine/internal/adapter/github/review/review_test.go` (drafts as records: `engine/internal/store/records_test.go:TestRecords`) |
| `test_issues_feedback_summaries_kv_teams` | covered | `engine/internal/store/store_test.go:TestScriptStateAndKV` (feedback: store/records_test.go:TestFeedbackFor; summaries go with the digest) |
| `test_naive_datetime_rejected` | dropped | Go times carry their zone; the store keeps Unix nanoseconds |
