import unittest
from unittest.mock import Mock

from ci_scope import find_verified_run, scoped_jobs


class ScopeTests(unittest.TestCase):
    def test_jobs_follow_their_dependencies(self):
        for paths, expected in (
            (["web/src/App.tsx"], set()),
            (["tools/server-updater/main.go"], {"tools"}),
            (["tests/installer/test_install.py"], {"installer"}),
            (["scripts/uninstall.sh"], {"installer"}),
            (["runtime-extensions/hysteria2/sources.sha256"], {"installer"}),
            ([".github/workflows/ci-scope.yml"], {"tools", "installer"}),
            (None, {"tools", "installer"}),
        ):
            with self.subTest(paths=paths):
                self.assertEqual(scoped_jobs(paths), expected)


class ReuseTests(unittest.TestCase):
    def setUp(self):
        self.event = {"ref": "refs/heads/main", "before": "base", "after": "merged"}
        self.pr = {"number": 42, "merge_commit_sha": "merged", "merged_at": "now",
                   "base": {"ref": "main"}, "head": {"sha": "head"}}
        self.run = {"id": 123, "run_attempt": 2, "conclusion": "success",
                    "head_repository": {"full_name": "owner/repo"}}
        self.artifact = {"name": "tested-input-42-base-tree-2", "expired": False}
        self.job = {"name": "auxiliary-e2e", "conclusion": "success"}
        self.routes = {
            "repos/owner/repo/commits/merged/pulls": [self.pr],
            "repos/owner/repo/actions/workflows/e2e.yml/runs": {"workflow_runs": [self.run]},
            "repos/owner/repo/actions/runs/123/artifacts": {"artifacts": [self.artifact]},
            "repos/owner/repo/actions/runs/123/attempts/2/jobs": {"jobs": [self.job]},
        }
        self.api = Mock(side_effect=lambda route, **query: self.routes[route])

    def lookup(self, tree="tree"):
        return find_verified_run("owner/repo", "e2e.yml", self.event, tree, {"auxiliary-e2e"}, self.api)

    def test_same_tree_and_base_with_passing_job_are_reused(self):
        self.assertEqual(self.lookup(), 123)
        self.api.assert_any_call(
            "repos/owner/repo/actions/workflows/e2e.yml/runs",
            event="pull_request", head_sha="head", status="success", per_page=10,
        )

    def test_direct_or_forced_push_runs_tests(self):
        self.pr["merge_commit_sha"] = "other"
        self.assertIsNone(self.lookup())
        self.pr["merge_commit_sha"] = "merged"
        self.event["forced"] = True
        self.assertIsNone(self.lookup())
        self.assertEqual(self.api.call_count, 1)

    def test_different_tree_base_or_attempt_runs_tests(self):
        self.assertIsNone(self.lookup(tree="different"))
        self.event["before"] = "different"
        self.assertIsNone(self.lookup())
        self.event["before"] = "base"
        self.artifact["name"] = "tested-input-42-base-tree-1"
        self.assertIsNone(self.lookup())

    def test_expired_evidence_or_skipped_job_runs_tests(self):
        self.artifact["expired"] = True
        self.assertIsNone(self.lookup())
        self.artifact["expired"] = False
        self.job["conclusion"] = "skipped"
        self.assertIsNone(self.lookup())


if __name__ == "__main__":
    unittest.main()
