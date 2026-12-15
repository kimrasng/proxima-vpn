import json
import os
import subprocess
from pathlib import Path
from urllib.parse import urlencode


REQUIRED_JOBS = {
    "ci.yml": {"backend", "lint-go", "frontend"},
    "e2e.yml": {"e2e", "direct-e2e", "relay-e2e", "auxiliary-e2e"},
}


def git(*args):
    return subprocess.check_output(["git", *args], timeout=20)


def changed_paths(base):
    if not base:
        return None
    try:
        paths = git("diff", "--no-renames", "--name-only", "-z", base, "HEAD", "--")
    except (subprocess.SubprocessError, OSError):
        return None
    return [os.fsdecode(path) for path in paths.split(b"\0") if path]


def scoped_jobs(paths):
    if paths is None:
        return {"tools", "installer"}

    jobs = set()
    for path in paths:
        if path.startswith(("tools/", ".github/")):
            jobs.add("tools")
        if path.startswith(("tests/installer/", "runtime-extensions/", ".github/")) or path in {
            "scripts/install.sh",
            "scripts/uninstall.sh",
            "scripts/update.sh",
            "scripts/history-runtime-manifest.sh",
        }:
            jobs.add("installer")
    return jobs


def tested_input(pr_number, base, tree, attempt):
    return f"tested-input-{pr_number}-{base}-{tree}-{attempt}"


def github_api(route, **query):
    if query:
        route += "?" + urlencode(query)
    return json.loads(subprocess.check_output(["gh", "api", route], timeout=20))


def find_verified_run(repo, workflow, event, tree, required, api=github_api):
    """Reuse a successful PR run only for the same merge input on main."""
    if event.get("forced") or event.get("ref") != "refs/heads/main":
        return None

    base, after = event["before"], event["after"]
    repo_path = f"repos/{repo}"
    merged_prs = [
        pr for pr in api(f"{repo_path}/commits/{after}/pulls")
        if pr.get("merged_at") and pr.get("merge_commit_sha") == after and pr["base"]["ref"] == "main"
    ]
    if len(merged_prs) != 1:
        return None

    pr = merged_prs[0]
    runs = api(
        f"{repo_path}/actions/workflows/{workflow}/runs",
        event="pull_request", head_sha=pr["head"]["sha"], status="success", per_page=10,
    )
    for run in runs["workflow_runs"]:
        head_repository = run.get("head_repository") or {}
        if head_repository.get("full_name") != repo or run["conclusion"] != "success":
            continue

        run_id, attempt = run["id"], run["run_attempt"]
        run_path = f"{repo_path}/actions/runs/{run_id}"
        marker = tested_input(pr["number"], base, tree, attempt)
        artifacts = api(f"{run_path}/artifacts", name=marker)
        if not any(item["name"] == marker and not item["expired"] for item in artifacts["artifacts"]):
            continue

        jobs = api(f"{run_path}/attempts/{attempt}/jobs", per_page=100)
        # The reusable scope job prefixes its name. The test jobs belong to
        # the caller and retain the original names in the Actions API.
        passed = {job["name"] for job in jobs["jobs"] if job["conclusion"] == "success"}
        if required <= passed:
            return run_id
    return None


def main():
    event = json.loads(Path(os.environ["GITHUB_EVENT_PATH"]).read_text())
    event_name = os.environ["GITHUB_EVENT_NAME"]
    workflow = os.environ["CI_WORKFLOW_FILE"]
    tree = git("rev-parse", "HEAD^{tree}").decode().strip()

    marker = ""
    reused_run = None
    jobs = scoped_jobs(None)
    if event_name == "pull_request":
        base = git("rev-parse", "HEAD^1").decode().strip()
        jobs = scoped_jobs(changed_paths(base))
        marker = tested_input(event["number"], base, tree, os.environ["GITHUB_RUN_ATTEMPT"])
        report = Path(os.environ["RUNNER_TEMP"]) / "ci-tested-input.txt"
        report.write_text(f"base={base}\ntree={tree}\n", encoding="utf-8")
    elif event_name == "push":
        required = REQUIRED_JOBS[workflow]
        if workflow == "ci.yml":
            required = required | scoped_jobs(changed_paths(event.get("before")))
        try:
            reused_run = find_verified_run(os.environ["GITHUB_REPOSITORY"], workflow, event, tree, required)
        except (subprocess.SubprocessError, OSError, KeyError, TypeError, ValueError) as error:
            print(f"Could not verify a prior PR run. Running tests. ({error})")

    with open(os.environ["GITHUB_OUTPUT"], "a", encoding="utf-8") as output:
        print(f"tested_input={marker}", file=output)
        print(f"run_tools={str('tools' in jobs).lower()}", file=output)
        print(f"run_installer={str('installer' in jobs).lower()}", file=output)
        print(f"reused_run={reused_run or ''}", file=output)
    if reused_run:
        url = f"{os.environ['GITHUB_SERVER_URL']}/{os.environ['GITHUB_REPOSITORY']}/actions/runs/{reused_run}"
        with open(os.environ["GITHUB_STEP_SUMMARY"], "a", encoding="utf-8") as summary:
            print(f"Reused [successful PR run {reused_run}]({url}) for the same source tree and base.", file=summary)


if __name__ == "__main__":
    main()
