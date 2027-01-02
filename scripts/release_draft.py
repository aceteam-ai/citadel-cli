#!/usr/bin/env python3
"""CI drafts unsigned releases; the operator signs/publishes locally.

No command retries a remote write. On an uncertain create/upload/publish, inspect
the remote state before rerunning. Signing keys are never accepted by CI mode.
"""

import argparse
import contextlib
import ctypes
import hashlib
import importlib.util
import io
import json
import os
import pathlib
import pwd
import re
import shutil
import stat
import subprocess
import sys
import tarfile
import tempfile
import threading
import zipfile

REPO = 'aceteam-ai/citadel-cli'
WORKFLOW = '.github/workflows/release-draft.yml'
DEFAULT_BRANCH = 'main'
MARKER = 'CITADEL_DRAFT_RECEIPT='
NOTARIZED_MARKER = 'CITADEL_NOTARIZED_MANIFEST_SHA256='
UNSIGNED_STATUS = 'Unsigned CI draft. Operator signing is required.'
SIGNED_STATUS = (
    'Signed release. Windows binaries are Authenticode-signed (publisher: AceTeam); '
    'macOS binaries are signed and notarized.'
)
APPLE_RECEIPT = 'macos-stage-a.json'
APPLE_ATTESTATION = 'macos-stage-a.json.sig'
APPLE_RECEIPT_VERSION = 3
PREFLIGHT_BINARY = pathlib.Path('/usr/bin/true')
WINDOWS_RECEIPT = 'windows-stage.json'
WINDOWS_RECEIPT_VERSION = 3
RECEIPTS = (APPLE_RECEIPT, WINDOWS_RECEIPT)
# The windows-desktop job of the CI run named in the receipt uploads this. Only
# the amd64 setup carries the app; the arm64 setup stays CLI-only.
DESKTOP_ARTIFACT = 'citadel-desktop-windows-amd64'
MAX_DESKTOP = 128 << 20
PLATFORMS = (
    'linux_amd64',
    'linux_arm64',
    'darwin_amd64',
    'darwin_arm64',
    'windows_amd64',
    'windows_arm64',
)
MAX_ARCHIVE = 512 << 20
spec = importlib.util.spec_from_file_location(
    'release_version', pathlib.Path(__file__).with_name('release_version.py')
)
version = importlib.util.module_from_spec(spec)
spec.loader.exec_module(version)
notary_spec = importlib.util.spec_from_file_location(
    'notarize_draft', pathlib.Path(__file__).with_name('notarize_draft.py')
)
notary = importlib.util.module_from_spec(notary_spec)
notary_spec.loader.exec_module(notary)
binding_spec = importlib.util.spec_from_file_location(
    'darwin_code_binding', pathlib.Path(__file__).with_name('darwin_code_binding.py')
)
binding = importlib.util.module_from_spec(binding_spec)
binding_spec.loader.exec_module(binding)

CI_DARWIN_ARTIFACT = 'darwin-ci-originals'
windows_spec = importlib.util.spec_from_file_location(
    'windows_sign', pathlib.Path(__file__).with_name('windows_sign.py')
)
windows = importlib.util.module_from_spec(windows_spec)
windows_spec.loader.exec_module(windows)


class Refused(Exception):
    """Fixed, non-sensitive operator error."""


def require(condition, message):
    if not condition:
        raise Refused(message)


def archive_names(tag):
    require(tag.startswith('v'), 'invalid release tag')
    version.parse_version((tag[1:] + '\n').encode('ascii'))
    return [
        f'citadel_{tag}_{p}' + ('.zip' if p.startswith('windows') else '.tar.gz')
        for p in PLATFORMS
    ]


def installer_names(tag):
    archive_names(tag)
    return [f'citadel_{tag}_windows_{arch}_setup.exe' for arch in ('amd64', 'arm64')]


def dmg_names(tag):
    archive_names(tag)
    return [f'citadel_{tag}_darwin_{arch}.dmg' for arch in ('amd64', 'arm64')]


def release_asset_names(tag):
    return archive_names(tag) + installer_names(tag) + dmg_names(tag)


def darwin_asset_names(tag):
    return [n for n in archive_names(tag) if '_darwin_' in n] + dmg_names(tag)


def windows_asset_names(tag):
    """The assets the Windows stage replaces: zips first, then setup programs."""
    return [n for n in archive_names(tag) if '_windows_' in n] + installer_names(tag)


GIT_STEPS = frozenset(
    {
        'status',
        'fetch',
        'rev-parse',
        'ls-remote',
        'push',
        'merge-base',
        'diff',
        'worktree',
        'add',
        'commit',
        'branch',
    }
)
GH_STEPS = frozenset({'api', 'run', 'release', 'pr'})
GO_STEPS = frozenset({'build', 'run'})


def step_label(argv):
    """Closed set of fixed labels. Never derived from argument values."""
    try:
        tool = argv[0]
        if tool.startswith('/'):
            tool = tool.rsplit('/', 1)[1]
        if tool == 'java':
            return 'windows signing'
        if tool in ('osslsigncode', 'openssl'):
            return 'windows verification'
        if tool == 'git':
            rest = argv[1:]
            while rest[:1] in (['-c'], ['-C']):
                rest = rest[2:]
            if rest[0] in GIT_STEPS:
                return f'git {rest[0]}'
        elif tool == 'gh' and argv[1] in GH_STEPS:
            return f'gh {argv[1]}'
        elif tool == 'go' and argv[1] in GO_STEPS:
            return f'go {argv[1]}'
        elif tool == 'bash':
            return 'homebrew tap'
        elif tool == 'xcrun':
            if argv[1:3] == ['notarytool', 'submit']:
                return 'notary submit'
            if argv[1:3] == ['notarytool', 'history']:
                return 'notary history'
            if argv[1:3] == ['stapler', 'staple']:
                return 'stapler staple'
            if argv[1:3] == ['stapler', 'validate']:
                return 'stapler validate'
        elif tool == 'codesign':
            if argv[1:3] == ['--force', '--sign']:
                return 'codesign sign'
            if argv[1:2] == ['--verify']:
                return 'codesign verify'
        elif tool == 'spctl' and argv[1:2] == ['--assess']:
            return 'gatekeeper assess'
        elif tool == 'hdiutil':
            if argv[1:2] == ['create']:
                return 'disk image create'
            if argv[1:2] == ['attach']:
                return 'disk image attach'
            if argv[1:2] == ['detach']:
                return 'disk image detach'
        elif tool == 'ditto' and argv[1:2] == ['-c']:
            return 'archive'
    except IndexError:
        pass
    return 'release command'


class Runner:
    def __init__(self, root):
        self.root = pathlib.Path(root).resolve()

    def run(self, argv, *, env=None, timeout=60):
        # Fixed errors only: gh stderr can contain remote data, and signing
        # errors can contain local key paths. Never echo argv or raw stderr.
        label = step_label(argv)

        def fail(detail):
            raise Refused(
                f'release command failed: {label} ({detail}); '
                'inspect state before retrying, no automatic retries'
            ) from None

        try:
            with tempfile.TemporaryFile() as output:
                subprocess.run(
                    argv,
                    cwd=self.root,
                    env=env,
                    check=True,
                    stdout=output,
                    stderr=subprocess.DEVNULL,
                    timeout=timeout,
                )
                output.seek(0)
                data = output.read((16 << 20) + 1)
                if len(data) > 16 << 20:
                    fail('output exceeded bound')
                return data.decode('utf-8')
        except subprocess.TimeoutExpired:
            fail(f'timed out after {timeout:g} s')
        except OSError:
            fail('could not start')
        except UnicodeError:
            fail('output was not UTF-8')
        except subprocess.CalledProcessError as error:
            code = error.returncode
            fail(f'exit {code}' if isinstance(code, int) else 'could not start')
        except subprocess.SubprocessError:
            fail('could not start')

    def api(self, path):
        return json.loads(self.run(['gh', 'api', f'repos/{REPO}/{path}']))

    def pages(self, path, key=None):
        # Bound pagination and refuse truncation rather than silently omit gates.
        result = []
        for page in range(1, 21):
            separator = '&' if '?' in path else '?'
            data = self.api(f'{path}{separator}page={page}&per_page=100')
            rows = data[key] if key else data
            require(isinstance(rows, list), 'invalid forge page')
            result.extend(rows)
            if len(rows) < 100:
                return result
        raise Refused('forge pagination bound exceeded')

    def git(self, *args):
        # Trust exactly this checkout. The CI container runs as a different uid
        # than the workspace owner; never use '*' or global config.
        return self.run(
            ['git', '-c', f'safe.directory={self.root}', *args]
        ).strip()

    def download(self, asset_id, path, size):
        self.stream([f'repos/{REPO}/releases/assets/{asset_id}',
                     '-H', 'Accept: application/octet-stream'], path, size)

    def download_artifact(self, artifact_id, path, size):
        self.stream([f'repos/{REPO}/actions/artifacts/{artifact_id}/zip'], path, size)

    def stream(self, request, path, size):
        # Download immutable IDs with an independent byte/time bound.
        argv = ['gh', 'api', *request]
        process = subprocess.Popen(
            argv, cwd=self.root, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL
        )
        timer = threading.Timer(300, process.kill)
        timer.start()
        try:
            with path.open('xb') as output:
                total = 0
                while block := process.stdout.read(min(65536, size + 1 - total)):
                    total += len(block)
                    require(total <= size, 'asset exceeded its declared size')
                    output.write(block)
            require(
                process.wait(timeout=5) == 0 and total == size,
                'asset download failed or was truncated',
            )
        finally:
            timer.cancel()
            if process.poll() is None:
                process.kill()
            process.wait()
            process.stdout.close()


def release_branch(tag):
    """The one branch a release may be cut, drafted and signed from.

    Derived from the tag, never from an event or a flag, so a stage cannot be
    pointed at main or at another release's branch.
    """
    archive_names(tag)  # Only a canonical stable tag has a release branch.
    return f'release/{tag}'


# A release branch is the trust anchor of its release: every stage runs that
# branch's own scripts. Refuse to proceed unless a ruleset makes the branch
# creatable only by admins, undeletable, not force-pushable, PR-only with at
# least one approving review, and gated by Build + Test. The ruleset itself (an
# admin setting) is the real control; this check, run from the branch's own
# code, is only a tripwire against misconfiguration. The main-side
# release-draft.yml step repeats the rule-type and Build + Test checks with code
# the branch cannot change.
REQUIRED_RULES = (
    'creation',
    'deletion',
    'non_fast_forward',
    'pull_request',
    'required_status_checks',
)


def check_release_rules(rules):
    require(isinstance(rules, list), 'invalid branch rules response')
    rules = [r for r in rules if isinstance(r, dict)]
    types = {r.get('type') for r in rules}
    for needed in REQUIRED_RULES:
        require(
            needed in types,
            f'release branch is not protected: missing {needed} rule; '
            'ask an admin to add the release/** ruleset',
        )
    # The release branch is the code the offline-key signer runs, so a pull
    # request rule that admits a merge without review does not protect it.
    # Several rulesets may apply; one rule that requires a review suffices.
    require(
        any(pull_request_approvals(r) >= 1 for r in rules if r.get('type') == 'pull_request'),
        'release branch is not protected: the pull_request rule requires no approving review',
    )
    contexts = set()
    for rule in rules:
        if rule.get('type') != 'required_status_checks':
            continue
        parameters = rule.get('parameters')
        checks = parameters.get('required_status_checks') if isinstance(parameters, dict) else None
        for check in checks if isinstance(checks, list) else []:
            if isinstance(check, dict):
                contexts.add(check.get('context'))
    require(
        'Build + Test' in contexts,
        'release branch is not protected: Build + Test is not a required check',
    )


def pull_request_approvals(rule):
    parameters = rule.get('parameters')
    count = (
        parameters.get('required_approving_review_count')
        if isinstance(parameters, dict)
        else None
    )
    # bool is an int subclass, and a JSON true is not a review count.
    return count if isinstance(count, int) and not isinstance(count, bool) else 0


def require_release_ruleset(runner, branch):
    check_release_rules(runner.pages(f'rules/branches/{branch}'))


def require_bump_only_version(runner, commit):
    """The release commit must change VERSION and nothing else."""
    require(
        runner.git('diff', '--name-only', commit + '^1', commit) == 'VERSION',
        'release commit must change only VERSION',
    )


def require_clean_tree(runner):
    require(
        not runner.git('status', '--porcelain', '--untracked-files=all'),
        'release requires a clean checkout, including untracked files',
    )


def clean_release_branch(runner, tag):
    """Return HEAD, which must equal the freshly fetched origin/release/<tag>."""
    branch = release_branch(tag)
    require_clean_tree(runner)
    runner.git(
        'fetch',
        '-q',
        'origin',
        f'+refs/heads/{branch}:refs/remotes/origin/{branch}',
        '--tags',
    )
    head = runner.git('rev-parse', 'HEAD')
    require(
        head == runner.git('rev-parse', f'refs/remotes/origin/{branch}'),
        f'release checkout must equal fresh origin/{branch}',
    )
    return head


def green_checks(checks, own_suite=None):
    latest = {}
    for check in checks:
        if (
            own_suite is not None
            and check.get('check_suite', {}).get('id') == own_suite
        ):
            continue
        require(
            check.get('app', {}).get('slug') == 'github-actions',
            'unrecognized check provider; inspect the release gate',
        )
        name = check['name']
        if name not in latest or check['id'] > latest[name]['id']:
            latest[name] = check
    require('Build + Test' in latest, 'required Build + Test gate is absent')
    require(
        latest['Build + Test']['conclusion'] == 'success',
        'required Build + Test gate did not pass',
    )
    require(
        all(
            c['status'] == 'completed'
            and c['conclusion'] in ('success', 'neutral', 'skipped')
            for c in latest.values()
        ),
        'exact-commit checks are not all green',
    )


def ci_identity(run, commit, workflow, event, branch):
    require(
        run.get('repository', {}).get('full_name') == REPO
        and run.get('head_repository', {}).get('full_name') == REPO
        and run.get('head_sha') == commit
        and run.get('head_branch') == branch
        and run.get('event') == event
        and run.get('path') == workflow
        and run.get('status') == 'completed'
        and run.get('conclusion') == 'success',
        'release CI provenance does not match the approved source',
    )


def draft_run_identity(runner, run, completed=False):
    """Check this workflow's own run, as GitHub really reports it.

    A workflow_run-triggered run is attributed to the default branch: its
    head_branch is main and its head_sha is the main commit whose
    release-draft.yml ran. The triggering release branch and commit are NOT
    properties of this run; ci_identity binds them through the CI run. So here
    the run must be on the default branch at a commit that is main's fresh tip
    or one of its ancestors, never a release or feature branch.
    """
    sha = run.get('head_sha')
    require(
        run.get('path') == WORKFLOW
        and run.get('event') == 'workflow_run'
        and run.get('repository', {}).get('full_name') == REPO
        and run.get('head_repository', {}).get('full_name') == REPO
        and run.get('head_branch') == DEFAULT_BRANCH
        and type(run.get('check_suite_id')) is int
        and isinstance(sha, str)
        and re.fullmatch('[0-9a-f]{40}', sha) is not None
        and (
            not completed
            or (run.get('status') == 'completed' and run.get('conclusion') == 'success')
        ),
        'invalid drafting workflow identity',
    )
    runner.git(
        'fetch', '-q', 'origin',
        f'+refs/heads/{DEFAULT_BRANCH}:refs/remotes/origin/{DEFAULT_BRANCH}',
    )
    tip = runner.git('rev-parse', f'refs/remotes/origin/{DEFAULT_BRANCH}')
    if sha != tip:
        try:
            runner.git('merge-base', '--is-ancestor', sha, tip)
        except Refused:
            raise Refused(
                'invalid drafting workflow identity: its commit is not on '
                f'{DEFAULT_BRANCH}'
            ) from None


def bumped_pr(prs, commit, branch):
    matches = [
        p
        for p in prs
        if p.get('merged_at')
        and p.get('merge_commit_sha') == commit
        and p.get('base', {}).get('ref') == branch
        and p.get('base', {}).get('repo', {}).get('full_name') == REPO
        and p.get('head', {}).get('repo', {}).get('full_name') == REPO
    ]
    require(
        len(matches) == 1, 'release must be the exact merge of one same-repo bump PR'
    )
    return matches[0]['number']


def digest(path):
    require(
        path.is_file() and not path.is_symlink() and path.stat().st_size <= MAX_ARCHIVE,
        'release file is nonregular or exceeds the size bound',
    )
    with path.open('rb') as file:
        return hashlib.file_digest(file, 'sha256').hexdigest()


def go_build_args(tag, output, package):
    # The updater reads the recorded -ldflags stamp without executing the file.
    # Go omits those flags with -trimpath, which makes provenance ambiguous.
    return [
        'go',
        'build',
        '-buildvcs=false',
        '-tags=ts_omit_peerapiserver',
        '-ldflags',
        f'-X github.com/aceteam-ai/citadel-cli/cmd.version={tag[1:]}',
        '-o',
        str(output),
        package,
    ]


def require_version_floor(runner, tag):
    """Legacy releases may move beyond committed VERSION. Never move back."""
    candidate = version.parse_version((tag[1:] + '\n').encode('ascii'))
    rows = runner.git('ls-remote', '--refs', '--tags', 'origin', 'refs/tags/v*')
    for line in rows.splitlines():
        fields = line.split()
        require(len(fields) == 2, 'invalid remote version inventory')
        remote = fields[1].removeprefix('refs/tags/')
        match = re.fullmatch(r'v([0-9]+\.[0-9]+\.[0-9]+)([-+].*)?', remote)
        if not match:
            continue  # Non-version labels are not release tags.
        floor = version.parse_version((match[1] + '\n').encode('ascii'))
        # A stable candidate outranks a prerelease with the same core. Equal
        # exact tags are allowed only for the separately source-bound retry.
        prerelease = bool(match[2] and match[2].startswith('-'))
        require(
            candidate > floor or (candidate == floor and (remote == tag or prerelease)),
            'release is below the remote version floor; prepare a newer bump',
        )


def require_tag_absent(runner, tag):
    """No remote tag of this name, at any commit, may exist before publication."""
    require(
        not runner.git('ls-remote', '--refs', 'origin', f'refs/tags/{tag}'),
        'release tag already exists before publication; inspect state, '
        'do not overwrite',
    )


def require_tag_at(runner, tag, source):
    # A lightweight ref (type commit) at exactly the receipt commit.
    tag_data = runner.api(f'git/ref/tags/{tag}')['object']
    require(
        tag_data.get('type') == 'commit' and tag_data.get('sha') == source,
        'remote release tag differs from the CI commit; inspect state, '
        'do not retry',
    )


def run_artifact(runner, run_id, name, limit, label):
    """Return the one unexpired artifact of that name from exactly this run."""
    catalog = runner.api(f'actions/runs/{run_id}/artifacts?per_page=100')
    require(isinstance(catalog, dict) and type(catalog.get('total_count')) is int
            and isinstance(catalog.get('artifacts'), list)
            and catalog['total_count'] == len(catalog['artifacts']) <= 100,
            f'{label} artifact inventory refused')
    matches = [item for item in catalog['artifacts']
               if isinstance(item, dict) and item.get('name') == name]
    require(len(matches) == 1 and matches[0].get('expired') is False
            and type(matches[0].get('size_in_bytes')) is int
            and 0 < matches[0]['size_in_bytes'] <= limit,
            f'{label} artifact is missing or oversized')
    return matches[0]


def fetch_desktop_app(runner, commit, ci_run, branch, directory):
    """Fetch the unsigned desktop app the approved CI run built from this commit.

    The caller has already bound `ci_run` to the source (ci_identity). The
    artifact must name that same run, commit and branch, is downloaded by its
    immutable ID, and must match the digest the forge recorded at upload.
    """
    item = run_artifact(runner, ci_run, DESKTOP_ARTIFACT, MAX_DESKTOP, 'CI desktop app')
    origin = item.get('workflow_run')
    require(isinstance(origin, dict) and origin.get('id') == int(ci_run)
            and origin.get('head_sha') == commit and origin.get('head_branch') == branch
            and type(item.get('id')) is int,
            'CI desktop app artifact does not match the approved source')
    bundle, app = directory / 'desktop-app.zip', directory / windows.DESKTOP_MEMBER
    runner.download_artifact(item['id'], bundle, item['size_in_bytes'])
    require(item.get('digest') == 'sha256:' + digest(bundle),
            'CI desktop app artifact digest mismatch')
    try:
        with zipfile.ZipFile(bundle) as archive:
            infos = archive.infolist()
            require([i.filename for i in infos] == [windows.DESKTOP_MEMBER]
                    and 0 < infos[0].file_size <= MAX_DESKTOP,
                    'CI desktop app artifact has unexpected files')
            with archive.open(infos[0]) as source, app.open('xb') as output:
                # zipfile stops at the declared size and checks the CRC.
                shutil.copyfileobj(source, output, 65536)
        with app.open('rb') as source:
            require(windows.pe_certificate_table(source, app.stat().st_size) is None
                    and windows.pe_machine(source) == windows.MACHINE_AMD64,
                    'CI desktop app is not an unsigned amd64 executable')
    except (zipfile.BadZipFile, windows.Refused):
        raise Refused('CI desktop app artifact is invalid') from None
    return app


def copy_macos_inputs(source, directory, tag):
    """Accept only the two unsigned DMGs and their matching CLI archives."""
    require(source and pathlib.Path(source).is_absolute(), 'macOS CI input directory is unavailable')
    source = pathlib.Path(source)
    names = darwin_asset_names(tag)
    require(source.is_dir() and not source.is_symlink()
            and {entry.name for entry in source.iterdir()} == set(names),
            'macOS CI inputs are incomplete or unexpected')
    for name in names:
        candidate = source / name
        require(candidate.is_file() and not candidate.is_symlink(),
                'macOS CI input is not a regular file')
        shutil.copyfile(candidate, directory / name)
        digest(directory / name)


def build_archives(runner, tag, directory, desktop, macos_inputs):
    names = archive_names(tag)
    copy_macos_inputs(macos_inputs, directory, tag)
    # Same gentle Go limits as release.sh, plus the CI container's hard CPU cap.
    environment = dict(os.environ, GOMAXPROCS='4', GOFLAGS='-p=4', CGO_ENABLED='0')
    for platform, name in zip(PLATFORMS, names):
        system, arch = platform.split('_')
        if system == 'darwin':
            continue
        with tempfile.TemporaryDirectory(prefix='citadel-build-') as temporary:
            temporary = pathlib.Path(temporary)
            members = (
                ['citadel.exe', 'citadel-start.exe']
                if system == 'windows'
                else ['citadel']
            )
            for member in members:
                package = (
                    './cmd/citadel-start'
                    if member.startswith('citadel-start')
                    else './cmd/citadel'
                )
                runner.run(
                    go_build_args(tag, temporary / member, package),
                    env=dict(environment, GOOS=system, GOARCH=arch),
                    timeout=900,
                )
            destination = directory / name
            if system == 'windows':
                with zipfile.ZipFile(
                    destination, 'w', compression=zipfile.ZIP_DEFLATED
                ) as archive:
                    for member in members:
                        archive.write(temporary / member, member)
                setup = directory / f'citadel_{tag}_windows_{arch}_setup.exe'
                runner.run([
                    'makensis', '-V2', f'-DOUTPUT_FILE={setup}',
                    f'-DSOURCE_EXE={temporary / "citadel.exe"}',
                    f'-DVERSION={tag[1:]}',
                    *([f'-DDESKTOP_EXE={desktop}'] if arch == 'amd64' else []),
                    'windows/installer.nsi',
                ], timeout=300)
            else:
                with tarfile.open(destination, 'w:gz') as archive:
                    archive.add(temporary / members[0], arcname=members[0])
    manifest = ''.join(
        f'{digest(directory / name)}  {name}\n' for name in release_asset_names(tag)
    )
    (directory / 'checksums.txt').write_text(manifest, encoding='ascii')
    runner.run(
        [
            'go',
            'run',
            './scripts/releasesign',
            'verify-assets',
            '--tag',
            tag,
            '--in',
            str(directory / 'checksums.txt'),
            '--dir',
            str(directory),
        ],
        env=environment,
        timeout=300,
    )


DARWIN_ORIGINALS_OUTPUT = 'darwin_originals=ready'


def mark_darwin_originals_ready():
    """Tell the workflow the candidate's Darwin originals were copied.

    The upload step runs only on this output, so a run with no release
    candidate (the usual main push) skips it instead of failing on a missing
    directory, while a candidate still uploads with if-no-files-found: error.
    """
    output = os.environ.get('GITHUB_OUTPUT', '')
    require(output and pathlib.Path(output).is_absolute(),
            'workflow step output is unavailable')
    with open(output, 'a', encoding='utf-8') as handle:
        handle.write(DARWIN_ORIGINALS_OUTPUT + '\n')


def ci_draft(runner, commit, ci_run, run_id):
    require(re.fullmatch('[0-9a-f]{40}', commit), 'invalid source commit')
    require(
        re.fullmatch('[1-9][0-9]*', ci_run) and re.fullmatch('[1-9][0-9]*', run_id),
        'invalid workflow run id',
    )
    # The tag names the release branch, so read it from the commit's own VERSION
    # change first (a local, read-only plan), then bind the checkout to that
    # branch before anything else is trusted.
    require_clean_tree(runner)
    before = runner.git('rev-parse', commit + '^1')
    candidate = version.plan(runner.root, before, commit)
    if not candidate['candidate']:
        # Nothing is drafted, so there is no release branch to bind. The
        # checkout must still be exactly the CI source.
        require(runner.git('rev-parse', 'HEAD') == commit, 'CI source is not the checkout')
        print(json.dumps(candidate))
        return
    tag = candidate['tag']
    branch = release_branch(tag)
    require_release_ruleset(runner, branch)
    require(clean_release_branch(runner, tag) == commit,
            f'CI source is not fresh {branch}')
    require_bump_only_version(runner, commit)
    require_version_floor(runner, tag)
    ci_identity(
        runner.api(f'actions/runs/{ci_run}'),
        commit,
        '.github/workflows/ci.yml',
        'push',
        branch,
    )
    own = runner.api(f'actions/runs/{run_id}')
    draft_run_identity(runner, own)
    green_checks(
        runner.pages(f'commits/{commit}/check-runs?filter=all', 'check_runs'),
        own['check_suite_id'],
    )
    pr = bumped_pr(
        runner.pages(f'commits/{commit}/pulls?state=closed'), commit, branch
    )
    # Refuse existing releases, even partial drafts. Never overwrite uncertain work.
    releases = runner.pages('releases')
    require(
        not any(r['tag_name'] == tag for r in releases),
        'release already exists; reconcile it instead of overwriting',
    )
    require_tag_absent(runner, tag)
    with tempfile.TemporaryDirectory(prefix='citadel-release-') as temporary:
        directory = pathlib.Path(temporary)
        staging = directory / 'desktop'
        staging.mkdir(mode=0o700)
        desktop = fetch_desktop_app(runner, commit, ci_run, branch, staging)
        desktop_digest = digest(desktop)
        build_archives(runner, tag, directory, desktop,
                       os.environ.get('CITADEL_CI_MACOS_INPUT_DIR'))
        require(
            clean_release_branch(runner, tag) == commit,
            f'{branch} moved during the build; draft refused',
        )
        green_checks(
            runner.pages(f'commits/{commit}/check-runs?filter=all', 'check_runs'),
            own['check_suite_id'],
        )
        require_version_floor(runner, tag)
        # CI never creates tags (the tag ruleset admits only an admin). The tag
        # is created when the admin-run publish mode publishes the draft.
        require_tag_absent(runner, tag)
        receipt = {
            'tag': tag,
            'commit': commit,
            'run_id': int(run_id),
            'ci_run': int(ci_run),
            'pr': pr,
            'checksums_sha256': digest(directory / 'checksums.txt'),
            'desktop_app_sha256': desktop_digest,
        }
        notes = directory / 'notes.txt'
        protocol_source = (runner.root / 'internal/protocol/protocol.go').read_text()
        protocol = re.findall(
            r'^const FabricProtocolVersion = ([0-9]+)$', protocol_source, re.MULTILINE
        )
        require(len(protocol) == 1, 'fabric protocol version could not be established')
        notes.write_text(
            UNSIGNED_STATUS + '\n'
            + f'\n**Fabric protocol: v{protocol[0]}** '
            '(node/control-plane wire contract).\n'
            + '\nDesktop app for macOS: after publication, download the '
            f'`citadel_{tag}_darwin_arm64.dmg` asset for Apple Silicon or '
            f'`citadel_{tag}_darwin_amd64.dmg` for Intel.\n'
            + MARKER
            + json.dumps(receipt, sort_keys=True)
            + '\n'
        )
        if os.environ.get('GITHUB_ACTIONS') == 'true':
            workspace = os.environ.get('GITHUB_WORKSPACE', '')
            require(workspace and pathlib.Path(workspace).is_absolute()
                    and pathlib.Path(workspace).resolve() == runner.root,
                    'CI workspace is unavailable or differs from the checkout')
            # upload-artifact resolves its relative path from this workspace.
            copy_dir = runner.root / 'ci-darwin-originals'
            copy_dir.mkdir(mode=0o700)
            for arch in ('amd64', 'arm64'):
                name = f'citadel_{tag}_darwin_{arch}.tar.gz'
                source = directory / name
                target = copy_dir / name
                shutil.copyfile(source, target)
                require(digest(source) == digest(target),
                        'CI original Darwin archive copy failed verification')
            # Both the copy and the upload gate must be ready before a draft
            # can be created; an error here leaves no remote release behind.
            mark_darwin_originals_ready()
        runner.run(
            [
                'gh',
                'release',
                'create',
                tag,
                '--repo',
                REPO,
                '--draft',
                '--target',
                commit,
                '--title',
                tag,
                '--notes-file',
                str(notes),
                *[str(directory / name) for name in release_asset_names(tag)],
                str(directory / 'checksums.txt'),
            ],
            timeout=900,
        )
        # Immutable Actions logs, not the editable release body, bind these bytes.
        print(MARKER + json.dumps(receipt, sort_keys=True))


def cut(runner, target):
    """Cut release/vX.Y.Z from fresh origin/main and open its VERSION-only bump PR.

    Main is never frozen and never carries the bump: the bump PR targets the new
    release branch, and every later stage runs from that branch. All refusals
    are read-only and precede the first remote write. Nothing is retried; after
    an uncertain write, inspect the remote branches and PR before rerunning.
    """
    require(
        os.environ.get('GITHUB_ACTIONS') != 'true', 'cutting a release is forbidden in CI'
    )
    require(
        isinstance(target, str) and re.fullmatch('[0-9.]+', target) is not None,
        'cut requires an explicit stable version such as 2.270.0',
    )
    version.parse_version((target + '\n').encode('ascii'))
    tag = 'v' + target
    branch = release_branch(tag)
    bump_branch = f'release-bump/{tag}'
    runner.git(
        'fetch', '-q', 'origin', '+refs/heads/main:refs/remotes/origin/main', '--tags'
    )
    source = runner.git('rev-parse', 'refs/remotes/origin/main')
    require(re.fullmatch('[0-9a-f]{40}', source), 'invalid main commit')
    require_release_ruleset(runner, branch)
    require_tag_absent(runner, tag)
    require_version_floor(runner, tag)
    for name in (branch, bump_branch):
        require(
            not runner.git('ls-remote', '--heads', 'origin', f'refs/heads/{name}'),
            'release branch already exists; inspect state, do not overwrite',
        )
    require(
        not any(r['tag_name'] == tag for r in runner.pages('releases')),
        'release already exists; reconcile it instead of cutting again',
    )
    # The exact commit that will be branched, not a branch name, must be green.
    green_checks(runner.pages(f'commits/{source}/check-runs?filter=all', 'check_runs'))
    with tempfile.TemporaryDirectory(prefix='citadel-cut-') as temporary:
        worktree = pathlib.Path(temporary) / 'bump'
        runner.git('worktree', 'add', '-q', '-b', bump_branch, str(worktree), source)
        succeeded = False
        try:
            version.bump(worktree, target)
            runner.run(['git', '-C', str(worktree), 'add', 'VERSION'])
            runner.run([
                'git', '-C', str(worktree), 'commit', '-q', '-m',
                f'chore(release): bump VERSION to {target}',
            ])
            changed = runner.run(
                ['git', '-C', str(worktree), 'diff', '--name-only', source, 'HEAD']
            ).split()
            require(changed == ['VERSION'], 'bump commit must change only VERSION')
            bump_commit = runner.run(
                ['git', '-C', str(worktree), 'rev-parse', 'HEAD']
            ).strip()
            # The first remote write, after every local step succeeded.
            # Create-only: an empty lease value means the ref must not exist.
            runner.git(
                'push', 'origin', f'{source}:refs/heads/{branch}',
                f'--force-with-lease=refs/heads/{branch}:',
            )
            runner.git(
                'push', 'origin', f'{bump_commit}:refs/heads/{bump_branch}',
                f'--force-with-lease=refs/heads/{bump_branch}:',
            )
            succeeded = True
        finally:
            # A cleanup failure must never hide the error that got us here.
            cleanup_error = None
            for argv in (
                ['git', '-C', str(runner.root), 'worktree', 'remove', '--force', str(worktree)],
                ['git', '-C', str(runner.root), 'branch', '-D', bump_branch],
            ):
                try:
                    runner.run(argv)
                except Refused as error:
                    cleanup_error = cleanup_error or error
            if cleanup_error is not None and succeeded:
                raise cleanup_error
    url = runner.run([
        'gh', 'pr', 'create', '--repo', REPO, '--base', branch, '--head', bump_branch,
        '--title', f'chore(release): bump VERSION to {target}',
        '--body',
        f'Context: cut of {branch} from main at {source}. The release is '
        f'drafted, signed and published from that branch only.\n\n'
        f'Changes: VERSION only. Merging this PR into {branch} starts the '
        f'unsigned CI draft for {tag}. Land any release fix on {branch} '
        f'before merging this PR.\n\n'
        'No issue: release bump.',
    ]).strip()
    print(f'Cut {branch} at {source}; bump PR: {url}')


def receipt_from(text):
    rows = [line.split(MARKER, 1)[1] for line in text.splitlines() if MARKER in line]
    require(len(rows) == 1, 'expected one CI draft receipt')
    receipt = json.loads(rows[0])
    require(
        set(receipt) == {'tag', 'commit', 'run_id', 'ci_run', 'pr', 'checksums_sha256',
                         'desktop_app_sha256'}
        and re.fullmatch('[0-9a-f]{40}', receipt['commit'])
        and re.fullmatch('[0-9a-f]{64}', receipt['checksums_sha256'])
        and re.fullmatch('[0-9a-f]{64}', receipt['desktop_app_sha256'])
        and all(
            type(receipt[k]) is int and receipt[k] > 0
            for k in ('run_id', 'ci_run', 'pr')
        ),
        'invalid draft receipt',
    )
    archive_names(receipt['tag'])
    return receipt


def signed_release_body(body, manifest_digest):
    """Return the body written at the last pre-publication body write.

    Only the first line changes, from the CI draft status to the signed status.
    The receipt and notarized marker lines are carried over byte for byte.
    """
    first, newline, rest = body.partition('\n')
    require(
        first == UNSIGNED_STATUS and newline == '\n' and SIGNED_STATUS not in rest,
        'draft status line is not the CI draft status',
    )
    result = SIGNED_STATUS + '\n' + rest.rstrip() + '\n' + NOTARIZED_MARKER + manifest_digest + '\n'
    require(
        receipt_from(result) == receipt_from(body)
        and notarized_manifest_digest(result) == manifest_digest
        and [line for line in result.splitlines() if MARKER in line]
        == [line for line in body.splitlines() if MARKER in line],
        'signed release body changed the receipt lines',
    )
    return result


def notarized_manifest_digest(text):
    rows = [line.split(NOTARIZED_MARKER, 1)[1]
            for line in text.splitlines() if line.startswith(NOTARIZED_MARKER)]
    require(len(rows) <= 1, 'duplicate notarized manifest marker')
    if not rows:
        return None
    require(re.fullmatch('[0-9a-f]{64}', rows[0]), 'invalid notarized manifest marker')
    return rows[0]


def patch_draft(runner, release, tag, *fields):
    """The only PATCH of a draft release; always restates its tag and target.

    The draft's tag does not exist yet. A PATCH that omits tag_name makes GitHub
    rename the draft to untagged-<hash>, which every later check then refuses.
    """
    runner.run(
        ['gh', 'api', '--method', 'PATCH', f'repos/{REPO}/releases/{release["id"]}',
         '-f', 'tag_name=' + tag,
         '-f', 'target_commitish=' + release['target_commitish'], *fields]
    )


def asset_snapshot(release, tag):
    # Field names only: the values come from the remote release.
    for field, valid in (
        ('tag_name', release.get('tag_name') == tag),
        ('prerelease', release.get('prerelease') is False),
        ('id', type(release.get('id')) is int),
    ):
        require(valid, f'release metadata mismatch: {field}')
    names = release_asset_names(tag) + ['checksums.txt']
    assets = release['assets']
    require(
        len(assets) <= len(names) + 4 and len({a['name'] for a in assets}) == len(assets),
        'unexpected or duplicate release assets',
    )
    present = set(a['name'] for a in assets)
    require(
        set(names) <= present
        and present - set(names) <= {*RECEIPTS, APPLE_ATTESTATION, 'checksums.txt.sig'}
        and (APPLE_RECEIPT in present) == (APPLE_ATTESTATION in present),
        'unexpected release assets',
    )
    for asset in assets:
        bound = (4096 if asset['name'] == APPLE_ATTESTATION else
                 65536 if asset['name'].startswith('checksums.txt')
                 or asset['name'] in RECEIPTS else MAX_ARCHIVE)
        require(
            asset.get('state') == 'uploaded'
            and type(asset.get('size')) is int
            and 0 < asset['size'] <= bound
            and type(asset.get('id')) is int,
            'asset is incomplete or exceeds the size bound',
        )
    return {
        a['name']: (a['id'], a['size'], a.get('digest'), a.get('updated_at'))
        for a in assets
    }


def rebuild_manifest(directory, tag):
    """Bind the archives and installers to the locally transformed bytes."""
    names = release_asset_names(tag)
    manifest = ''.join(f'{digest(directory / name)}  {name}\n' for name in names)
    (directory / 'checksums.txt').write_text(manifest, encoding='ascii')


def replace_notarized_assets(runner, release, initial, directory, tag, *, manifest=False, platform='apple'):
    """Replace exactly the current stage's assets on an unchanged draft.

    Each deletion uses the immutable asset ID. A partial remote write stops and
    requires operator reconciliation; it is never retried automatically.
    """
    if manifest:
        names, added = ['checksums.txt'], ['checksums.txt.sig']
    elif platform == 'windows':
        names, added = windows_asset_names(tag), [WINDOWS_RECEIPT]
    else:
        names, added = darwin_asset_names(tag), [APPLE_RECEIPT, APPLE_ATTESTATION]
    current = runner.api(f'releases/{release["id"]}')
    require(
        current['id'] == release['id']
        and current['body'] == release['body']
        and current['draft'] is True
        and current['target_commitish'] == release['target_commitish']
        and asset_snapshot(current, tag) == initial,
        'draft changed before notarized asset replacement',
    )
    for name in names:
        runner.run(['gh', 'api', '--method', 'DELETE',
                    f'repos/{REPO}/releases/assets/{initial[name][0]}'])
    runner.run(
        ['gh', 'release', 'upload', tag,
         *[str(directory / name) for name in names],
         *[str(directory / name) for name in added], '--repo', REPO],
        timeout=900,
    )
    updated = runner.api(f'releases/{release["id"]}')
    actual = asset_snapshot(updated, tag)
    require(
        updated['id'] == release['id']
        and updated['draft'] is True
        and updated['body'] == release['body']
        and updated['target_commitish'] == release['target_commitish']
        and all(actual[name][2] == 'sha256:' + digest(directory / name)
                for name in (*names, *added))
        and all(actual[name] == initial[name] for name in initial if name not in names),
        'notarized draft asset replacement is uncertain',
    )
    return actual


def apple_receipt_from(directory, tag, source, release_id, ci_receipt, other_new=None):
    """Validate the closed Stage A attestation and bind its exact archive bytes.

    Apple assessments are recorded attestations from the maintainer, not an
    independent Apple-service verification on the manifest-signing machine.
    `other_new` maps the Windows assets another stage may have replaced to the
    digests that stage's own receipt claims; that stage validates them exactly.
    """
    other_new = other_new or {}
    path = directory / APPLE_RECEIPT
    require(path.is_file() and not path.is_symlink() and path.stat().st_size <= 65536,
            'stage A receipt is missing or oversized')
    def unique(pairs):
        result = {}
        for key, value in pairs:
            require(key not in result, 'duplicate stage A receipt field')
            result[key] = value
        return result
    record = json.loads(path.read_text(encoding='utf-8'), object_pairs_hook=unique)
    require(isinstance(record, dict) and set(record) == {
        'version', 'tag', 'commit', 'release_id', 'original_digests', 'darwin', 'dmg'
    }, 'invalid stage A receipt')
    require(type(record['version']) is int and record['version'] == APPLE_RECEIPT_VERSION
            and record['tag'] == tag and record['commit'] == source
            and type(record['release_id']) is int and record['release_id'] == release_id,
            'stage A receipt source mismatch')
    old = record['original_digests']
    require(isinstance(old, dict) and set(old) == set(release_asset_names(tag))
            and all(isinstance(x, str) and re.fullmatch('[0-9a-f]{64}', x) for x in old.values()),
            'invalid original stage A digests')
    manifest = ''.join(f'{old[name]}  {name}\n' for name in release_asset_names(tag)).encode('ascii')
    require(hashlib.sha256(manifest).hexdigest() == ci_receipt['checksums_sha256'],
            'stage A original digests differ from the successful CI build')
    require(isinstance(record['darwin'], dict) and set(record['darwin']) == {'amd64', 'arm64'},
            'invalid stage A architecture set')
    require(isinstance(record['dmg'], dict) and set(record['dmg']) == {'amd64', 'arm64'},
            'stage A DMG record is missing')
    for platform, name in zip(PLATFORMS, archive_names(tag)):
        if platform.startswith('darwin_'):
            row = record['darwin'][platform.split('_')[1]]
            require(isinstance(row, dict) and set(row) == {
                'old_sha256', 'new_sha256', 'binary_sha256', 'notary_submission_id',
                'notary_status', 'codesign_verified', 'hardened_runtime',
                'timestamp_requested', 'codesign_notarization_verified', 'team_id'
            }, 'invalid stage A assessment')
            require(row['old_sha256'] == old[name] and row['notary_status'] == 'Accepted'
                    and all(row[key] is True for key in ('codesign_verified', 'hardened_runtime',
                                                        'timestamp_requested', 'codesign_notarization_verified'))
                    and isinstance(row['notary_submission_id'], str)
                    and re.fullmatch(r'[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}', row['notary_submission_id'])
                    and isinstance(row['team_id'], str) and re.fullmatch('[A-Z0-9]{10}', row['team_id'])
                    and all(isinstance(row[key], str) and re.fullmatch('[0-9a-f]{64}', row[key])
                            for key in ('new_sha256', 'binary_sha256')),
                    'stage A assessment was not accepted')
            require(digest(directory / name) == row['new_sha256'], 'stage A archive digest mismatch')
            with tarfile.open(directory / name, 'r:gz') as archive:
                members = archive.getmembers()
                require(len(members) == 1 and members[0].name == 'citadel'
                        and members[0].isfile() and 0 < members[0].size <= MAX_ARCHIVE,
                        'stage A archive member mismatch')
                with archive.extractfile(members[0]) as binary:
                    require(hashlib.file_digest(binary, 'sha256').hexdigest() == row['binary_sha256'],
                            'stage A binary digest mismatch')
                    try:
                        team = notary.macho_signature(binary, members[0].size, platform.split('_')[1])
                    except notary.Refused:
                        raise Refused('stage A Mach-O signature metadata refused') from None
                    require(team == row['team_id'], 'stage A Mach-O signing team mismatch')
        else:
            require(digest(directory / name) in (old[name], other_new.get(name)),
                    'non-Darwin asset changed after CI')
    for name in installer_names(tag):
        require(digest(directory / name) in (old[name], other_new.get(name)),
                'Windows installer changed after CI')
    for arch, name in zip(('amd64', 'arm64'), dmg_names(tag)):
        row = record['dmg'][arch]
        require(isinstance(row, dict) and set(row) == {
            'old_sha256', 'new_sha256', 'bundled_binary_sha256',
            'app_notary_submission_id', 'dmg_notary_submission_id',
            'app_notary_status', 'dmg_notary_status', 'app_codesign_verified',
            'dmg_codesign_verified', 'app_stapled', 'dmg_stapled',
            'app_assessed', 'hardened_runtime', 'timestamp_requested', 'team_id',
        }, 'invalid stage A DMG assessment')
        require(row['old_sha256'] == old[name]
                and row['new_sha256'] == digest(directory / name)
                and row['bundled_binary_sha256'] == record['darwin'][arch]['binary_sha256']
                and row['team_id'] == record['darwin'][arch]['team_id']
                and all(row[key] is True for key in (
                    'app_codesign_verified', 'dmg_codesign_verified', 'app_stapled',
                    'dmg_stapled', 'app_assessed', 'hardened_runtime', 'timestamp_requested'))
                and row['app_notary_status'] == row['dmg_notary_status'] == 'Accepted'
                and all(isinstance(row[key], str) and re.fullmatch(
                    r'[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}', row[key])
                    for key in ('app_notary_submission_id', 'dmg_notary_submission_id')),
                'stage A DMG assessment was not accepted')
    require(record['darwin']['amd64']['team_id'] == record['darwin']['arm64']['team_id'],
            'stage A signing teams differ')
    return record


def pinned_apple_team_id():
    """Read the release host's local pin, never a value from a draft or argv."""
    path = (pathlib.Path(pwd.getpwuid(os.getuid()).pw_dir)
            / '.config/citadel-release/expected-apple-team-id')
    try:
        fd = os.open(path, os.O_RDONLY | os.O_CLOEXEC | os.O_NOFOLLOW)
        try:
            info = os.fstat(fd)
            require(stat.S_ISREG(info.st_mode) and info.st_uid == os.getuid()
                    and not info.st_mode & 0o022 and info.st_size <= 16,
                    'local Apple team pin is unavailable')
            value = os.read(fd, 17).decode('ascii').strip()
        finally:
            os.close(fd)
    except (OSError, UnicodeError):
        raise Refused('local Apple team pin is unavailable') from None
    require(re.fullmatch('[A-Z0-9]{10}', value) is not None,
            'local Apple team pin is invalid')
    return value


def _one_darwin_binary(archive_path, output):
    """Extract one bounded regular member from a digest-checked archive."""
    try:
        with tarfile.open(archive_path, 'r|gz') as archive:
            member = archive.next()
            require(member is not None and member.name == 'citadel'
                    and member.isfile() and 32 <= member.size <= MAX_ARCHIVE,
                    'CI Darwin archive member refused')
            source = archive.extractfile(member)
            require(source is not None, 'CI Darwin archive member refused')
            with output.open('xb') as target:
                remaining = member.size
                while remaining:
                    block = source.read(min(65536, remaining))
                    require(block, 'CI Darwin archive member truncated')
                    target.write(block)
                    remaining -= len(block)
            require(archive.next() is None, 'CI Darwin archive has extra members')
            return member.size
    except (OSError, tarfile.TarError):
        raise Refused('CI Darwin archive could not be read') from None


def verify_ci_darwin_binding(runner, directory, tag, ci_receipt, record):
    """Compare signed code with CI originals retained by the drafting run."""
    team = pinned_apple_team_id()
    require(all(row['team_id'] == team for row in record['darwin'].values()),
            'Darwin signing team differs from local pin')
    run_artifact(runner, ci_receipt['run_id'], CI_DARWIN_ARTIFACT,
                 2 * MAX_ARCHIVE + (1 << 20), 'CI Darwin')
    originals = directory / 'ci-darwin-originals'
    originals.mkdir(mode=0o700)
    runner.run(['gh', 'run', 'download', str(ci_receipt['run_id']),
                '--name', CI_DARWIN_ARTIFACT, '--dir', str(originals),
                '--repo', REPO], timeout=300)
    names = {f'citadel_{tag}_darwin_{arch}.tar.gz' for arch in ('amd64', 'arm64')}
    require({path.name for path in originals.iterdir()} == names,
            'CI Darwin artifact has unexpected files')
    for arch in ('amd64', 'arm64'):
        name = f'citadel_{tag}_darwin_{arch}.tar.gz'
        original = originals / name
        info = original.lstat()
        require(stat.S_ISREG(info.st_mode) and 0 < info.st_size <= MAX_ARCHIVE
                and digest(original) == record['original_digests'][name],
                'CI Darwin artifact differs from the drafting run')
        old_file = directory / f'ci-darwin-{arch}'
        new_file = directory / f'signed-darwin-{arch}'
        old_size = _one_darwin_binary(original, old_file)
        new_size = _one_darwin_binary(directory / name, new_file)
        try:
            with old_file.open('rb') as old, new_file.open('rb') as new:
                binding.verify(old, old_size, new, new_size, arch, team, notary)
        except binding.Refused:
            raise Refused('Darwin code does not match CI and the pinned team') from None
        finally:
            old_file.unlink(missing_ok=True)
            new_file.unlink(missing_ok=True)


def manifest_digests(path, tag):
    """Parse the CI manifest into {asset: sha256}. It is bound to the CI log receipt."""
    rows = {}
    for line in path.read_text(encoding='ascii').splitlines():
        fields = line.split('  ')
        require(len(fields) == 2 and re.fullmatch('[0-9a-f]{64}', fields[0]) and fields[1] not in rows,
                'invalid CI manifest')
        rows[fields[1]] = fields[0]
    require(set(rows) == set(release_asset_names(tag)), 'CI manifest does not list the release assets')
    return rows


def load_receipt(path, label):
    """Read one closed JSON receipt, refusing duplicate keys and oversize files."""
    require(path.is_file() and not path.is_symlink() and path.stat().st_size <= 65536,
            f'{label} receipt is missing or oversized')
    def unique(pairs):
        result = {}
        for key, value in pairs:
            require(key not in result, f'duplicate {label} receipt field')
            result[key] = value
        return result
    return json.loads(path.read_text(encoding='utf-8'), object_pairs_hook=unique)


def receipt_claims(directory, kind):
    """Loose, never-trusted view of the digests another stage's receipt claims.

    The owning validator checks each claim against the actual bytes; this only
    lets the other validator accept an asset that stage legitimately replaced.
    """
    path = directory / (APPLE_RECEIPT if kind == 'apple' else WINDOWS_RECEIPT)
    if not path.is_file():
        return {}
    try:
        record = json.loads(path.read_text(encoding='utf-8'))
        if kind == 'apple':
            archives = {f'citadel_{record["tag"]}_darwin_{arch}.tar.gz': row['new_sha256']
                        for arch, row in record['darwin'].items()}
            dmgs = {f'citadel_{record["tag"]}_darwin_{arch}.dmg': row['new_sha256']
                    for arch, row in record['dmg'].items()}
            return archives | dmgs
        return {name: row['new_sha256'] for name, row in record['windows'].items()}
    except (ValueError, KeyError, TypeError, AttributeError):
        return {}


def windows_receipt_from(directory, tag, source, release_id, ci_receipt, other_new=None):
    """Validate the closed Windows stage attestation and bind its exact asset bytes.

    The structural Authenticode check is not signature verification: the stage
    verified signatures with osslsigncode, and this machine receives the receipt
    digest from that operator out of band. `other_new` is as for the Apple check.
    """
    other_new = other_new or {}
    record = load_receipt(directory / WINDOWS_RECEIPT, 'Windows stage')
    require(isinstance(record, dict) and set(record) == {
        'version', 'tag', 'commit', 'release_id', 'original_digests', 'windows'
    }, 'invalid Windows stage receipt')
    require(type(record['version']) is int and record['version'] == WINDOWS_RECEIPT_VERSION
            and record['tag'] == tag and record['commit'] == source
            and type(record['release_id']) is int and record['release_id'] == release_id,
            'Windows stage receipt source mismatch')
    old = record['original_digests']
    require(isinstance(old, dict) and set(old) == set(release_asset_names(tag))
            and all(isinstance(x, str) and re.fullmatch('[0-9a-f]{64}', x) for x in old.values()),
            'invalid original Windows stage digests')
    manifest = ''.join(f'{old[name]}  {name}\n' for name in release_asset_names(tag)).encode('ascii')
    require(hashlib.sha256(manifest).hexdigest() == ci_receipt['checksums_sha256'],
            'Windows stage original digests differ from the successful CI build')
    names = windows_asset_names(tag)
    require(isinstance(record['windows'], dict) and set(record['windows']) == set(names),
            'invalid Windows stage asset set')
    row_keys = {'unsigned_sha256', 'signed_sha256', 'signer_subject',
                'signature_verified', 'eku_verified', 'timestamped'}
    for name in names:
        entry = record['windows'][name]
        require(isinstance(entry, dict) and set(entry) == {'old_sha256', 'new_sha256', 'files'}
                and all(isinstance(entry[k], str) and re.fullmatch('[0-9a-f]{64}', entry[k])
                        for k in ('old_sha256', 'new_sha256'))
                and entry['old_sha256'] == old[name] and isinstance(entry['files'], dict),
                'invalid Windows stage asset entry')
        require(digest(directory / name) == entry['new_sha256'], 'Windows stage asset digest mismatch')
        zipped = name.endswith('.zip')
        members = list(windows.ZIP_MEMBERS) if zipped else [name, 'citadel.exe', 'Uninstall.exe']
        if name.endswith('_windows_amd64_setup.exe'):
            members.append(windows.DESKTOP_MEMBER)
        require(set(entry['files']) == set(members), 'invalid Windows stage file set')
        for member in members:
            row = entry['files'][member]
            require(isinstance(row, dict) and set(row) == row_keys
                    and all(isinstance(row[k], str) and re.fullmatch('[0-9a-f]{64}', row[k])
                            for k in ('unsigned_sha256', 'signed_sha256'))
                    and row['signature_verified'] is True and row['eku_verified'] is True
                    and row['timestamped'] is True
                    and isinstance(row['signer_subject'], str)
                    and re.fullmatch(r'[\x20-\x7e]{1,512}', row['signer_subject'])
                    and re.search(r'(?:^|,)\s*CN\s*=\s*AceTeam\s*(?:,|$)', row['signer_subject']),
                    'Windows stage assessment was not accepted')
            if not zipped and member == name:
                require(row['signed_sha256'] == entry['new_sha256'],
                        'Windows stage setup digests are inconsistent')
        if zipped:
            try:
                with zipfile.ZipFile(directory / name) as archive:
                    infos = archive.infolist()
                    require([i.filename for i in infos] == list(windows.ZIP_MEMBERS)
                            and all(not i.is_dir() and 0 < i.file_size <= MAX_ARCHIVE for i in infos),
                            'Windows stage archive member mismatch')
                    for info in infos:
                        row = entry['files'][info.filename]
                        with archive.open(info) as member:
                            data = member.read(info.file_size + 1)
                        require(len(data) == info.file_size, 'Windows stage binary is truncated')
                        require(hashlib.sha256(data).hexdigest() == row['signed_sha256'],
                                'Windows stage binary digest mismatch')
                        require(windows.pe_certificate_table(io.BytesIO(data), len(data)) is not None,
                                'Windows stage binary carries no Authenticode signature')
            except zipfile.BadZipFile:
                raise Refused('Windows stage archive is invalid') from None
        else:
            arch = 'amd64' if '_windows_amd64_' in name else 'arm64'
            archive_name = f'citadel_{tag}_windows_{arch}.zip'
            require(entry['files']['citadel.exe']
                    == record['windows'][archive_name]['files']['citadel.exe'],
                    'Windows setup binary differs from the signed archive')
            require(arch != 'amd64' or entry['files'][windows.DESKTOP_MEMBER]['unsigned_sha256']
                    == ci_receipt['desktop_app_sha256'],
                    'Windows setup app differs from the CI build')
            with (directory / name).open('rb') as setup:
                require(windows.pe_certificate_table(setup, (directory / name).stat().st_size) is not None,
                        'Windows stage setup carries no Authenticode signature')
    for platform, name in zip(PLATFORMS, archive_names(tag)):
        if platform.startswith('darwin_'):
            require(digest(directory / name) in (old[name], other_new.get(name)),
                    'macOS asset changed after CI')
        elif platform.startswith('linux_'):
            require(digest(directory / name) == old[name], 'Linux asset changed after CI')
    return record


def sign_draft(runner, tag, *, notarize=False, notary_profile='citadel-notary', publish=False,
               windows_stage=None):
    archive_names(tag)
    require(not (notarize and windows_stage is not None), 'run one stage at a time')
    stage = notarize or windows_stage is not None
    if notarize:
        notary.valid_profile(notary_profile)
        require(sys.platform == 'darwin', 'Apple-only stage requires macOS')
    require(os.environ.get('GITHUB_ACTIONS') != 'true', 'signing is forbidden in CI')
    branch = release_branch(tag)
    require_release_ruleset(runner, branch)
    head = clean_release_branch(runner, tag)
    require_version_floor(runner, tag)
    releases = [r for r in runner.pages('releases') if r['tag_name'] == tag]
    require(len(releases) == 1, 'expected one release for the tag')
    release = runner.api(f'releases/{releases[0]["id"]}')
    initial = asset_snapshot(release, tag)
    if stage:
        require(
            release.get('draft') is True and 'checksums.txt.sig' not in initial
            and (APPLE_RECEIPT if notarize else WINDOWS_RECEIPT) not in initial,
            'a platform stage requires an unsigned draft without its own receipt; '
            'reconcile partial work manually',
        )
    receipt = receipt_from(release['body'])
    require(receipt['tag'] == tag, 'draft tag/source mismatch')
    source = receipt['commit']
    if release['draft']:
        # CI pushes no tag: the draft must name the exact source commit, and the
        # tag must not exist yet. Publishing below creates it as the admin.
        require(
            release['target_commitish'] == source,
            'draft target differs from the CI commit',
        )
        require_tag_absent(runner, tag)
    # Equality, not descent: a commit landed on the branch after the draft
    # would otherwise become the code that handles a draft it did not build.
    require(head == source, f'{branch} moved after the draft; cut a new release')
    require_bump_only_version(runner, source)
    if windows_stage is not None:
        # The setup is rebuilt locally, so both packaging inputs must be the
        # exact files that produced the CI draft at the receipt commit.
        try:
            runner.git('diff', '--quiet', source, 'HEAD', '--',
                       'windows/installer.nsi', 'windows/upgrade.ps1',
                       'scripts/export-nsis-uninstaller.py')
        except Refused:
            raise Refused('Windows packaging files differ from the CI source; create a new draft') from None
    # The draft run is attributed to main; the release source is bound by the
    # receipt (matched to this run's log below) and the CI run check after it.
    draft_run_identity(
        runner, runner.api(f'actions/runs/{receipt["run_id"]}'), completed=True
    )
    logs = runner.run(
        ['gh', 'run', 'view', str(receipt['run_id']), '--repo', REPO, '--log'],
        timeout=120,
    )
    require(
        receipt_from(logs) == receipt, 'editable draft differs from the CI log receipt'
    )
    ci_identity(
        runner.api(f'actions/runs/{receipt["ci_run"]}'),
        source,
        '.github/workflows/ci.yml',
        'push',
        branch,
    )
    # The original draft workflow has now completed, so every check must pass.
    green_checks(runner.pages(f'commits/{source}/check-runs?filter=all', 'check_runs'))
    pr = runner.api(f'pulls/{receipt["pr"]}')
    require(bumped_pr([pr], source, branch) == receipt['pr'], 'bump PR provenance changed')
    if not release['draft']:
        # Published retry (tap only): the tag must already be at the commit.
        require_tag_at(runner, tag, source)
    with tempfile.TemporaryDirectory(prefix='citadel-sign-') as temporary:
        directory = pathlib.Path(temporary)
        for name in initial:
            runner.download(initial[name][0], directory / name, initial[name][1])
            require(initial[name][2] == 'sha256:' + digest(directory / name),
                    'downloaded asset differs from the draft snapshot')
        checksums = directory / 'checksums.txt'
        notarized_digest = notarized_manifest_digest(release['body'])
        if stage:
            # The other platform's receipt, if present, is validated by the
            # manifest-signing step; a stage only checks its own inputs.
            require(notarized_digest is None, 'a platform stage requires an unsigned CI draft')
        else:
            if APPLE_RECEIPT in initial:
                expected = os.environ.get('CITADEL_APPLE_STAGE_A_SHA256', '')
                actual = digest(directory / APPLE_RECEIPT)
                require(not expected or (re.fullmatch('[0-9a-f]{64}', expected) is not None
                                        and actual == expected),
                        'explicit stage A receipt digest disagrees with attestation')
                runner.run(
                    ['go', 'run', './scripts/releasesign', 'verify-attest',
                     '--tag', tag, '--release-id', str(release['id']),
                     '--commit', source, '--receipt', str(directory / APPLE_RECEIPT),
                     '--sig', str(directory / APPLE_ATTESTATION)],
                    timeout=120,
                )
                apple_record = apple_receipt_from(
                    directory, tag, source, release['id'], receipt,
                    receipt_claims(directory, 'windows'))
            else:
                require(not release['draft'] and 'checksums.txt.sig' in initial,
                        'stage A receipt is missing; run the Apple-only stage first')
            if WINDOWS_RECEIPT in initial:
                expected = os.environ.get('CITADEL_WINDOWS_STAGE_SHA256', '')
                require(re.fullmatch('[0-9a-f]{64}', expected) is not None
                        and digest(directory / WINDOWS_RECEIPT) == expected,
                        'Windows stage receipt requires the digest from the Windows-stage operator')
                windows_receipt_from(directory, tag, source, release['id'], receipt,
                                     receipt_claims(directory, 'apple'))
            else:
                require(not release['draft'] and 'checksums.txt.sig' in initial,
                        'Windows stage receipt is missing; run the Windows stage first')
            if release['draft'] and APPLE_RECEIPT in initial:
                verify_ci_darwin_binding(runner, directory, tag, receipt, apple_record)
        if notarized_digest is not None:
            require(
                not stage and 'checksums.txt.sig' in initial,
                'notarized draft is incomplete; reconcile before retrying',
            )
        require(
            digest(checksums) == (notarized_digest or receipt['checksums_sha256']),
            'checksums differ from the notarized release manifest'
            if notarized_digest else 'checksums differ from the successful CI build',
        )
        staged = APPLE_RECEIPT in initial or WINDOWS_RECEIPT in initial
        if stage:
            originals = manifest_digests(checksums, tag)
            # The other stage may already have replaced its assets, so this
            # stage's inputs are bound to the CI manifest individually.
            own = darwin_asset_names(tag) if notarize else windows_asset_names(tag)
            require(all(digest(directory / name) == originals[name] for name in own),
                    'stage inputs differ from the successful CI build')
        if staged and 'checksums.txt.sig' not in initial:
            require(not publish, 'sign the staged manifest before publication')
            rebuild_manifest(directory, tag)
        runner.run(
            [
                'go',
                'run',
                './scripts/releasesign',
                'verify-assets',
                '--tag',
                tag,
                '--in',
                str(checksums),
                '--dir',
                str(directory),
            ],
            timeout=300,
        )
        if windows_stage is not None:
            rows = windows_stage.sign_assets(
                runner, directory, tag,
                [n for n in windows_asset_names(tag) if n.endswith('.zip')], installer_names(tag),
                receipt['desktop_app_sha256'])
            for name in windows_asset_names(tag):
                rows[name].update(old_sha256=originals[name], new_sha256=digest(directory / name))
            record = {'version': WINDOWS_RECEIPT_VERSION, 'tag': tag, 'commit': source,
                      'release_id': release['id'], 'original_digests': originals, 'windows': rows}
            (directory / WINDOWS_RECEIPT).write_text(json.dumps(record, sort_keys=True) + '\n', encoding='ascii')
            windows_receipt_from(directory, tag, source, release['id'], receipt,
                                 receipt_claims(directory, 'apple'))
            replace_notarized_assets(runner, release, initial, directory, tag, platform='windows')
            print('Windows stage complete. Draft retained for manifest signing on the release machine.')
            print('WINDOWS_STAGE_SHA256=' + digest(directory / WINDOWS_RECEIPT))
            return
        if notarize:
            # Refuse before any Apple notary submission when the receipt
            # could not be attested afterwards.
            check_attestation_key(runner)
            metadata = notary.notarize_release_assets(runner, directory, tag, notary_profile)
            record = {'version': APPLE_RECEIPT_VERSION, 'tag': tag, 'commit': source, 'release_id': release['id'],
                      'original_digests': originals, **metadata}
            for arch in ('amd64', 'arm64'):
                name = f'citadel_{tag}_darwin_{arch}.tar.gz'
                record['darwin'][arch].update(old_sha256=originals[name], new_sha256=digest(directory / name))
                dmg = f'citadel_{tag}_darwin_{arch}.dmg'
                record['dmg'][arch].update(old_sha256=originals[dmg], new_sha256=digest(directory / dmg))
            (directory / APPLE_RECEIPT).write_text(json.dumps(record, sort_keys=True) + '\n', encoding='ascii')
            apple_receipt_from(directory, tag, source, release['id'], receipt,
                               receipt_claims(directory, 'windows'))
            runner.run(
                ['go', 'run', './scripts/releasesign', 'attest',
                 '--tag', tag, '--release-id', str(release['id']),
                 '--commit', source, '--receipt', str(directory / APPLE_RECEIPT),
                 '--out', str(directory / APPLE_ATTESTATION)],
                env=local_go_env(),
                timeout=120,
            )
            replace_notarized_assets(runner, release, initial, directory, tag)
            print('Apple-only stage complete. Draft retained for manifest signing on the release machine.')
            print('STAGE_A_SHA256=' + digest(directory / APPLE_RECEIPT))
            return
        signature = directory / 'checksums.txt.sig'
        require(not publish or signature.exists(), 'signed manifest is required for publication')
        if not signature.exists():
            require(release.get('draft') is True, 'unsigned published release refused')
            key = os.environ.get('CITADEL_RELEASE_SIGNING_KEY') or str(
                pathlib.Path.home()
                / '.config/citadel-release/release-signing-ed25519.pem'
            )
            runner.run(
                [
                    'go',
                    'run',
                    './scripts/releasesign',
                    'sign',
                    '--key',
                    key,
                    '--tag',
                    tag,
                    '--in',
                    str(checksums),
                    '--out',
                    str(signature),
                ],
                timeout=300,
            )
        runner.run(
            [
                'go',
                'run',
                './scripts/releasesign',
                'verify',
                '--tag',
                tag,
                '--in',
                str(checksums),
                '--sig',
                str(signature),
            ],
            timeout=300,
        )
        # Re-read after all validation and signing. Never publish changed assets.
        current = runner.api(f'releases/{release["id"]}')
        require(
            current['id'] == release['id']
            and current['body'] == release['body']
            and current['target_commitish'] == release['target_commitish']
            and current['draft'] == release['draft']
            and asset_snapshot(current, tag) == initial,
            'draft changed during signing',
        )
        if staged and 'checksums.txt.sig' not in initial:
            # Computed before any remote write. This is the last body write before
            # publication: the publish run only re-reads and compares this body.
            notarized_body = signed_release_body(release['body'], digest(checksums))
            snapshot = replace_notarized_assets(runner, release, initial, directory, tag, manifest=True)
            patch_draft(runner, release, tag, '-f', 'body=' + notarized_body)
            updated = runner.api(f'releases/{release["id"]}')
            require(
                updated['id'] == release['id']
                and updated['draft'] is True
                and updated['body'] == notarized_body
                and updated['target_commitish'] == release['target_commitish']
                and asset_snapshot(updated, tag) == snapshot,
                'notarized draft receipt update is uncertain',
            )
            print('Signed draft verified. Review it, then publish with '
                  f'scripts/release.sh --publish-draft {tag}')
            return
        snapshot = initial
        if release['draft'] and not publish:
            print('Signed draft verified; publication remains a separate operation')
            return
        # The release API has no transactional asset-set condition on publish.
        # Minimize the window; immutable publication and updater signature/hash
        # verification still fail closed if another trusted writer races it.
        require_version_floor(runner, tag)
        final = runner.api(f'releases/{release["id"]}')
        require(
            final['id'] == release['id']
            and final['body'] == release['body']
            and final['draft'] == release['draft']
            and final['target_commitish'] == release['target_commitish']
            and asset_snapshot(final, tag) == snapshot,
            'release changed immediately before publication',
        )
        if release['draft']:
            require_tag_absent(runner, tag)
            patch_draft(runner, release, tag, '-F', 'draft=false', '-f', 'make_latest=legacy')
        # Publication created the tag as this admin; it must be at the source.
        require_tag_at(runner, tag, source)
        # Published, verified retries can finish a failed tap update without
        # republishing, replacing any asset, or resigning.
        require_version_floor(runner, tag)
        runner.run(
            ['bash', 'scripts/update-homebrew-tap.sh', tag[1:]],
            env=dict(os.environ, CHECKSUMS_FILE=str(checksums)),
            timeout=300,
        )
    print('Signed release published; Homebrew tap updated')


def keychain_unlocked(path):
    """Read the file keychain's current unlock bit; do not prompt or unlock."""
    security = ctypes.CDLL('/System/Library/Frameworks/Security.framework/Security')
    core = ctypes.CDLL('/System/Library/Frameworks/CoreFoundation.framework/CoreFoundation')
    security.SecKeychainOpen.argtypes = (ctypes.c_char_p, ctypes.POINTER(ctypes.c_void_p))
    security.SecKeychainOpen.restype = ctypes.c_int32
    security.SecKeychainGetStatus.argtypes = (ctypes.c_void_p,
                                              ctypes.POINTER(ctypes.c_uint32))
    security.SecKeychainGetStatus.restype = ctypes.c_int32
    core.CFRelease.argtypes = (ctypes.c_void_p,)
    core.CFRelease.restype = None
    reference = ctypes.c_void_p()
    if security.SecKeychainOpen(os.fsencode(path), ctypes.byref(reference)) != 0:
        return False
    try:
        status = ctypes.c_uint32()
        return (security.SecKeychainGetStatus(reference, ctypes.byref(status)) == 0
                and bool(status.value & 1))  # kSecUnlockStateStatus
    finally:
        core.CFRelease(reference)


@contextlib.contextmanager
def stage_a_lock(path=None):
    """Exclude concurrent manual and agent Apple stages for this user."""
    import fcntl
    path = pathlib.Path(path or stage_a_lock_path())
    flags = os.O_CREAT | os.O_RDWR | os.O_NOFOLLOW
    try:
        descriptor = os.open(path, flags, 0o600)
    except OSError:
        raise Refused('Apple stage A lock is unavailable') from None
    try:
        info = os.fstat(descriptor)
        require(info.st_uid == os.getuid() and stat.S_ISREG(info.st_mode)
                and not info.st_mode & 0o077, 'Apple stage A lock is unavailable')
        try:
            fcntl.flock(descriptor, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            raise Refused('Apple stage A is already running') from None
        except OSError:
            raise Refused('Apple stage A lock is unavailable') from None
        yield
    finally:
        os.close(descriptor)


def local_go_env():
    """Run Go with the installed toolchain only, never a downloaded one."""
    return {**os.environ, 'GOTOOLCHAIN': 'local'}


def check_attestation_key(runner):
    """Require a usable stage A attestation private key; prints only a key id."""
    try:
        runner.run(['go', 'run', './scripts/releasesign', 'check-attest-key'],
                   env=local_go_env(), timeout=120)
    except Refused:
        raise Refused('stage A attestation private key is unavailable or invalid') from None


def stage_a_lock_path():
    return pathlib.Path('/tmp') / f'citadel-stage-a-{os.getuid()}.lock'


def apple_preflight(runner, *, notary_profile='citadel-notary'):
    """Check local stage A prerequisites without reading or changing a draft."""
    require(sys.platform == 'darwin', 'Apple preflight requires macOS')
    require(os.environ.get('GITHUB_ACTIONS') != 'true',
            'Apple preflight is forbidden in CI')
    notary.valid_profile(notary_profile)

    def checked(action, reason):
        try:
            return action()
        except (Refused, notary.Refused, OSError, ValueError, TypeError, AttributeError):
            raise Refused(reason) from None

    keychain = checked(lambda: notary.selected_keychain(runner),
                       'selected keychain is unavailable or has the wrong owner')
    require(checked(lambda: keychain_unlocked(keychain),
                    'selected keychain is locked or unavailable'),
            'selected keychain is locked or unavailable')
    _, identity = checked(lambda: notary.login_identity(runner, keychain),
                          'expected one Developer ID Application identity in selected keychain')

    with tempfile.TemporaryDirectory(prefix='citadel-apple-preflight-') as temporary:
        binary = pathlib.Path(temporary) / 'probe'
        checked(lambda: shutil.copyfile(PREFLIGHT_BINARY, binary),
                'system signing probe is unavailable')
        binary.chmod(0o700)
        checked(lambda: runner.run(
            ['codesign', '--force', '--sign', identity, '--keychain', keychain,
             '--options', 'runtime', '--timestamp=none', str(binary)], timeout=60),
            'Developer ID signing probe failed')
        checked(lambda: runner.run(
            ['codesign', '--verify', '--strict', '--verbose=2', str(binary)], timeout=30),
            'Developer ID signing verification failed')

    history = ['xcrun', 'notarytool', 'history', '--keychain-profile', notary_profile,
               *notary.notary_keychain_args(keychain)]
    # Show the command to rerun without the absolute keychain path, which
    # carries the operator's home directory.
    hint = ' '.join('~/Library/Keychains/' + pathlib.Path(part).name
                    if part == keychain else part for part in history)
    checked(lambda: runner.run(history, timeout=60),
            f'notary profile query failed; run `{hint}` to see the cause')
    releases = checked(lambda: runner.api('releases?per_page=1'),
                       'GitHub release read failed')
    require(isinstance(releases, list), 'GitHub release read failed')

    def go_requirement():
        directives = (runner.root / 'go.mod').read_text()
        required = []
        for name in ('go', 'toolchain'):
            match = re.search(rf'^{name}\s+(?:go)?(\d+)\.(\d+)(?:\.(\d+))?\s*$',
                              directives, re.MULTILINE)
            if name == 'go':
                require(match is not None, 'Go toolchain does not satisfy go.mod')
            if match:
                required.append(tuple(int(part or 0) for part in match.groups()))
        output = runner.run(['go', 'version'], env=local_go_env(), timeout=15)
        installed = re.fullmatch(r'go version go(\d+)\.(\d+)(?:\.(\d+))?\s+\S+\s*',
                                 output)
        require(installed is not None, 'Go toolchain does not satisfy go.mod')
        actual = tuple(int(part or 0) for part in installed.groups())
        require(actual >= max(required), 'Go toolchain does not satisfy go.mod')

    checked(go_requirement, 'Go toolchain does not satisfy go.mod')
    check_attestation_key(runner)
    print('Apple stage A preflight passed; no draft was changed.')


STALE_STAGE_A_SECONDS = 2 * 60 * 60
STATUS_TAG = re.compile(r'v[0-9]{1,9}\.[0-9]{1,9}\.[0-9]{1,9}')
STATUS_STALE_EXIT = 2


def draft_stage(release):
    """Classify a draft by uploaded asset names: no download or verification.

    A stage A receipt counts only with its attestation, because stage B refuses
    one without the other.
    """
    names = {a.get('name') for a in release.get('assets') or ()
             if isinstance(a, dict) and a.get('state') == 'uploaded'}
    if 'checksums.txt.sig' in names:
        return 'signed'
    if APPLE_RECEIPT in names and APPLE_ATTESTATION in names:
        return 'stage_a_done'
    return 'unsigned'


def draft_age_seconds(release, now):
    """Seconds since the forge created the draft, or None when unreadable."""
    import datetime
    created = release.get('created_at')
    if not isinstance(created, str):
        return None
    try:
        when = datetime.datetime.fromisoformat(created.replace('Z', '+00:00'))
    except ValueError:
        return None
    if when.tzinfo is None:
        return None
    age = (now - when).total_seconds()
    return int(age) if age >= 0 else None


def draft_status(runner, *, now=None, out=None):
    """Report each draft's stage and age; never change anything.

    Returns the tags that have gone STALE_STAGE_A_SECONDS without stage A. A
    draft whose age cannot be read counts as stale, so a bad timestamp raises
    the alert instead of hiding a stuck release.
    """
    import datetime
    now = now or datetime.datetime.now(datetime.timezone.utc)
    out = out or sys.stdout
    stale = []
    drafts = [r for r in runner.pages('releases')
              if isinstance(r, dict) and r.get('draft') is True]
    for release in drafts:
        # The tag is remote data: print it only in the expected shape.
        tag = release.get('tag_name')
        label = tag if isinstance(tag, str) and STATUS_TAG.fullmatch(tag) else '<invalid tag>'
        stage = draft_stage(release)
        age = draft_age_seconds(release, now)
        age_text = 'unknown' if age is None else f'{age // 60}m'
        late = stage == 'unsigned' and (age is None or age >= STALE_STAGE_A_SECONDS)
        print(f'draft {label} stage={stage} age={age_text}'
              + (' STALE_STAGE_A' if late else ''), file=out)
        if late:
            stale.append(label)
    if not drafts:
        print('no drafts', file=out)
    if stale:
        print(f'ALERT: {len(stale)} draft(s) without stage A after '
              f'{STALE_STAGE_A_SECONDS // 3600} hours', file=out)
    return stale


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest='command', required=True)
    ci = commands.add_parser('ci')
    ci.add_argument('--commit', required=True)
    ci.add_argument('--ci-run', required=True)
    ci.add_argument('--run', required=True)
    sign = commands.add_parser('sign')
    sign.add_argument('tag')
    apple = commands.add_parser('apple')
    apple.add_argument('tag')
    apple.add_argument('--notary-profile', default='citadel-notary')
    preflight = commands.add_parser('preflight')
    preflight.add_argument('--notary-profile', default='citadel-notary')
    windows_stage = commands.add_parser('windows')
    windows_stage.add_argument('tag')
    windows_stage.add_argument('--endpoint', required=True)
    windows_stage.add_argument('--account', required=True)
    windows_stage.add_argument('--profile', required=True)
    publication = commands.add_parser('publish')
    publication.add_argument('tag')
    cutting = commands.add_parser('cut')
    cutting.add_argument('version')
    commands.add_parser('status')
    args = parser.parse_args()
    runner = Runner(pathlib.Path(__file__).resolve().parent.parent)
    try:
        if args.command == 'ci':
            ci_draft(runner, args.commit, args.ci_run, args.run)
        elif args.command == 'cut':
            cut(runner, args.version)
        elif args.command == 'status':
            return STATUS_STALE_EXIT if draft_status(runner) else 0
        elif args.command == 'preflight':
            apple_preflight(runner, notary_profile=args.notary_profile)
        elif args.command == 'apple':
            require(sys.platform == 'darwin', 'Apple-only stage requires macOS')
            with stage_a_lock():
                sign_draft(runner, args.tag, notarize=True,
                           notary_profile=args.notary_profile)
        elif args.command == 'windows':
            archive_names(args.tag)
            require(os.environ.get('GITHUB_ACTIONS') != 'true', 'signing is forbidden in CI')
            signer = windows.prepare(args.endpoint, args.account, args.profile, os.environ)
            sign_draft(runner, args.tag, windows_stage=signer)
        else:
            sign_draft(runner, args.tag, notarize=args.command == 'apple',
                       notary_profile=getattr(args, 'notary_profile', 'citadel-notary'),
                       publish=args.command == 'publish')
    except (Refused, notary.Refused, windows.Refused, version.VersionError) as error:
        print(f'Release refused: {error}. No automatic retries.', file=sys.stderr)
        return 1
    except (OSError, ValueError, KeyError, TypeError, tarfile.TarError, zipfile.BadZipFile):
        print(
            'Release refused. Inspect CI/draft state before retrying. '
            'No automatic retries.',
            file=sys.stderr,
        )
        return 1
    return 0


if __name__ == '__main__':
    sys.exit(main())
