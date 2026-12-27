"""Mattermost file hooks. Python 3 standard library only; no template installation."""
import base64
import contextlib
import errno
import fcntl
import hashlib
import http.client
import json
import os
import re
import signal
import socket
import ssl
import stat
import sys
import time
import unicodedata
import urllib.error
import urllib.request
import uuid

BASE = '.orpheus/mattermost'


class ProtocolError(ValueError):
    """A fixed, developer-written validation message; never include input values."""


class HookFailure(Exception):
    def __init__(self, stage, cause):
        super().__init__(stage)
        self.stage, self.cause = stage, cause


@contextlib.contextmanager
def step(stage):
    try:
        yield
    except HookFailure:
        raise
    except Exception as error:
        raise HookFailure(stage, error) from None


def safe_error(error):
    # Never format arbitrary exception messages: they can contain URLs, tokens,
    # server response bodies, workspace paths, or input file contents.
    if isinstance(error, urllib.error.HTTPError):
        code = error.code if type(error.code) is int else 'unknown'
        return f'HTTPError: HTTP {code}'
    if isinstance(error, urllib.error.URLError):
        reason = error.reason
        if isinstance(reason, OSError):
            return 'URLError: ' + safe_error(reason)
        return 'URLError: network request failed'
    if isinstance(error, socket.gaierror):
        code = error.errno if type(error.errno) is int else 'unknown'
        return f'gaierror: errno={code}; DNS lookup failed'
    if isinstance(error, ssl.SSLCertVerificationError):
        return 'SSLCertVerificationError: TLS certificate verification failed'
    if isinstance(error, ssl.SSLError):
        return 'SSLError: TLS connection failed'
    if isinstance(error, (TimeoutError, socket.timeout)):
        return type_name(error) + ': operation timed out'
    if isinstance(error, OSError):
        code = error.errno
        if type(code) is int:
            return f'{type_name(error)}: errno={code} ({errno.errorcode.get(code, "UNKNOWN")})'
        return type_name(error) + ': I/O operation failed'
    if isinstance(error, ProtocolError):
        return 'validation failed: ' + str(error)
    if isinstance(error, json.JSONDecodeError):
        return 'JSONDecodeError: invalid JSON'
    if isinstance(error, KeyError):
        return 'KeyError: required field or environment variable is missing'
    for kind in (ValueError, TypeError, AttributeError, IndexError, RuntimeError):
        if isinstance(error, kind):
            return type_name(error) + ': invalid value or unexpected state'
    return type_name(error) + ': unexpected failure'


def type_name(error):
    name = type(error).__name__
    return name if re.fullmatch('[A-Za-z_][A-Za-z0-9_]{0,63}', name) else 'Exception'


def report_failure(error):
    stage, cause = 'unknown', error
    if isinstance(error, HookFailure):
        stage, cause = error.stage, error.cause
    print(f'Mattermost file hook failed: stage={stage}; {safe_error(cause)}', file=sys.stderr)


def require(ok, message):
    if not ok:
        raise ProtocolError(message)


def digest(data):
    return hashlib.sha256(data).hexdigest()


def encode(value):
    # Match Go's compact JSON and HTML escaping for artifact identities.
    text = json.dumps(value, ensure_ascii=False, separators=(',', ':'), allow_nan=False)
    for char in '<>&\u2028\u2029':
        text = text.replace(char, '\\u%04x' % ord(char))
    return text.encode('utf-8')


def valid_id(value):
    return isinstance(value, str) and re.fullmatch('[a-z0-9]{26}', value) is not None


def valid_run(value):
    try:
        return str(uuid.UUID(value)) == value
    except (ValueError, TypeError, AttributeError):
        return False


def safe_name(name):
    name = name.replace('\\', '/').split('/')[-1]
    result = ''
    for char in name:
        char = '_' if unicodedata.category(char) == 'Cc' or char in '/\\:' else char
        if len((result + char).encode()) > 180:
            break
        result += char
    return result.strip(' .') or 'attachment'


def batch_path(anchor):
    return f'{BASE}/input/batches/{anchor}'


def manifest_path(anchor):
    return batch_path(anchor) + '/manifest.json'


def index_path(run):
    return f'{BASE}/runs/{run}/input-index.json'


def batch_ref(request):
    checksum = hashlib.sha256(encode(request)).digest()
    return request['anchor_post_id'] + ':' + base64.urlsafe_b64encode(checksum).decode().rstrip('=')


def batch_content(request):
    return {k: v for k, v in request.items()
            if k not in ('previous_index', 'previous_batch', 'delivered_batches')}


def index_page(request):
    refs = request.get('delivered_batches') or []
    batches = [manifest_path(ref.partition(':')[0]) for ref in refs]
    batches.append(manifest_path(request['anchor_post_id']))
    page = dict(schema=1, previous=request.get('previous_index', ''), batches=batches)
    if refs:
        page['delivered_batches'] = refs
    if page['previous']:
        page['previous_batch'] = request.get('previous_batch', '')
    return page


def validate_request(request):
    require(request['schema'] == 1 and request['source_id'] and
            all(valid_id(request[k]) for k in ('channel_id', 'root_id', 'anchor_post_id')),
            'invalid input identity')
    for file in request.get('files') or []:
        require(all(valid_id(file[k]) for k in ('post_id', 'file_id', 'channel_id')) and
                file['path'] == f"{BASE}/input/files/{file['file_id']}/{safe_name(file['name'])}",
                'invalid attachment path or identity')
    require(all(request['limits'][k] > 0 for k in
                ('max_file_bytes', 'max_image_bytes', 'max_batch_bytes', 'max_per_post')),
            'invalid attachment limits')


class Store:
    """All components opened relative to directory FDs; never follow symlinks."""
    def __init__(self, workspace):
        self.root = os.open(workspace, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)

    def close(self):
        os.close(self.root)

    @contextlib.contextmanager
    def parent(self, name, create=False):
        parts = name.split('/')
        require(all(p not in ('', '.', '..') for p in parts), 'invalid workspace path')
        fd = os.dup(self.root)
        try:
            for part in parts[:-1]:
                if create:
                    try:
                        os.mkdir(part, 0o700, dir_fd=fd)
                    except FileExistsError:
                        pass
                child = os.open(part, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=fd)
                os.close(fd)
                fd = child
            yield fd, parts[-1]
        finally:
            os.close(fd)

    def mkdir(self, name):
        with self.parent(name + '/.entry', True):
            pass

    def read(self, name, limit):
        with self.parent(name) as (fd, leaf):
            raw = os.open(leaf, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK, dir_fd=fd)
            with os.fdopen(raw, 'rb') as stream:
                info = os.fstat(stream.fileno())
                require(stat.S_ISREG(info.st_mode) and info.st_size <= limit, 'invalid file type or size')
                data = stream.read(limit + 1)
                require(len(data) <= limit, 'file limit exceeded')
                return data

    def write(self, name, data):
        with self.parent(name, True) as (fd, leaf):
            try:
                require(not stat.S_ISLNK(os.stat(leaf, dir_fd=fd, follow_symlinks=False).st_mode),
                        'workspace symlink rejected')
            except FileNotFoundError:
                pass
            temp = '.tmp-' + uuid.uuid4().hex
            try:
                raw = os.open(temp, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600, dir_fd=fd)
                with os.fdopen(raw, 'wb') as stream:
                    stream.write(data)
                    stream.flush()
                    os.fsync(stream.fileno())
                os.replace(temp, leaf, src_dir_fd=fd, dst_dir_fd=fd)
                os.fsync(fd)
            finally:
                try:
                    os.unlink(temp, dir_fd=fd)
                except FileNotFoundError:
                    pass

    def json(self, name, value):
        self.write(name, encode(value))

    def load(self, name, limit=1 << 20):
        return json.loads(self.read(name, limit))

    @contextlib.contextmanager
    def lock(self, name):
        with self.parent(name, True) as (fd, leaf):
            raw = os.open(leaf, os.O_RDWR | os.O_CREAT | os.O_NOFOLLOW | os.O_NONBLOCK, 0o600, dir_fd=fd)
            with os.fdopen(raw, 'rb') as stream:
                require(stat.S_ISREG(os.fstat(raw).st_mode), 'invalid lock file')
                fcntl.flock(stream, fcntl.LOCK_EX)
                yield

    def batch(self, request):
        raw = encode(request)
        try:
            old = self.load(batch_path(request['anchor_post_id']) + '/request.json', 65536)
            require(batch_content(old) == batch_content(request), 'batch identity conflict')
        except FileNotFoundError:
            pass
        return raw, dict(schema=1, source_id=request['source_id'], anchor_post_id=request['anchor_post_id'],
                         request_hash=digest(raw), files=[])

    def save_file(self, file, data, request_hash):
        require(file['status'] == 'ready' and len(data) == file['size_bytes'] and
                digest(data) == file['sha256'], 'invalid downloaded file')
        self.write(file['path'], data)
        self.json(f"{BASE}/input/files/{file['file_id']}/cache.json", dict(file, request_hash=request_hash))

    def file_matches(self, path, size, expected, checksums):
        with self.parent(path) as (fd, leaf):
            info = os.stat(leaf, dir_fd=fd, follow_symlinks=False)
        if not stat.S_ISREG(info.st_mode) or info.st_size != size:
            return False
        # Reuse the measured digest, never another batch's verdict about it.
        key = (info.st_dev, info.st_ino, info.st_size, info.st_mtime_ns, info.st_ctime_ns)
        if key not in checksums:
            data = self.read(path, size)
            checksums[key] = digest(data) if len(data) == size else None
        return checksums[key] is not None and checksums[key] == expected

    def cached(self, file, info, checksums, request_hash=None):
        try:
            old = self.load(f"{BASE}/input/files/{file['file_id']}/cache.json", 4096)
            # A live download has a fresh permission check. History with a
            # missing verdict needs evidence from this specific batch.
            if not isinstance(old, dict) or request_hash is not None and old.get('request_hash') != request_hash:
                return None
            if any(old[k] != file[k] for k in ('path', 'file_id', 'post_id')):
                return None
            if old['size_bytes'] != info['size'] or old['mime'] != info['mime_type']:
                return None
            if self.file_matches(file['path'], old['size_bytes'], old['sha256'], checksums):
                return dict(file, size_bytes=old['size_bytes'], mime=old['mime'],
                            sha256=old['sha256'], status='ready')
        except (FileNotFoundError, ValueError, KeyError, TypeError, RecursionError):
            pass
        return None

    def prepare(self, source, request, checksums=None, excluded_posts=()):
        if checksums is None:
            checksums = {}
        validate_request(request)
        with self.lock(batch_path(request['anchor_post_id']) + '/.lock'):
            raw, manifest = self.batch(request)
            self.write(batch_path(request['anchor_post_id']) + '/request.json', raw)
            total, counts = 0, {}
            history = None
            for original in request.get('files') or []:
                file = dict(original)
                file.pop('reason', None)
                if file['post_id'] in excluded_posts:
                    file['status'] = 'unavailable'
                counts[file['post_id']] = counts.get(file['post_id'], 0) + 1
                if counts[file['post_id']] > request['limits']['max_per_post']:
                    file['status'] = 'file_limit_exceeded'
                if file.get('status', '') not in ('', 'ready'):
                    manifest['files'].append(file)
                    continue
                if not 0 <= file['size_bytes'] <= request['limits']['max_batch_bytes'] - total:
                    file['status'] = 'batch_limit_exceeded'
                else:
                    with self.lock(f"{BASE}/input/files/{file['file_id']}/.lock"):
                        try:
                            if file['origin'] == 'thread_history' and history is None:
                                history = False
                                with step('file_post'):
                                    history = history_files(source, request)
                            info, status = inspect_input(source, request, file, history)
                        except HookFailure as failure:
                            file['reason'] = input_reason(failure)
                            info, status = {}, 'unavailable'
                        if status:
                            file['status'] = status
                        elif info['size'] > request['limits']['max_batch_bytes'] - total:
                            file['status'] = 'batch_limit_exceeded'
                        else:
                            cached = self.cached(file, info, checksums)
                            if cached:
                                file = cached
                            else:
                                try:
                                    data = read_input('file_download', source.download, file['file_id'], info['size'])
                                    if len(data) != info['size']:
                                        raise HookFailure('file_download', ProtocolError('download size mismatch'))
                                except HookFailure as failure:
                                    file.update(status='download_failed', reason=input_reason(failure))
                                else:
                                    file.update(size_bytes=len(data), mime=info['mime_type'],
                                                sha256=digest(data), status='ready')
                                    self.save_file(file, data, manifest['request_hash'])
                if file.get('status') == 'ready':
                    total += file['size_bytes']
                manifest['files'].append(file)
            self.json(manifest_path(request['anchor_post_id']), manifest)
            return manifest

    def import_input(self, stream):
        def record():
            raw = stream.readline(65536)
            require(raw.endswith(b'\n'), 'invalid import record')
            return json.loads(raw)
        request = record()
        validate_request(request)
        with self.lock(batch_path(request['anchor_post_id']) + '/.lock'):
            raw, manifest = self.batch(request)
            total, counts = 0, {}
            for expected in request.get('files') or []:
                file = record()
                require(all(file[k] == expected[k] for k in ('file_id', 'post_id', 'path', 'channel_id')),
                        'imported file mismatch')
                counts[file['post_id']] = counts.get(file['post_id'], 0) + 1
                if file.get('status') == 'ready':
                    limit = request['limits']['max_image_bytes' if file['mime'].startswith('image/') else 'max_file_bytes']
                    require(0 <= file['size_bytes'] <= min(limit, request['limits']['max_batch_bytes'] - total)
                            and counts[file['post_id']] <= request['limits']['max_per_post'], 'import exceeds limit')
                    data = stream.read(file['size_bytes'])
                    with self.lock(f"{BASE}/input/files/{file['file_id']}/.lock"):
                        self.save_file(file, data, manifest['request_hash'])
                    total += file['size_bytes']
                manifest['files'].append(file)
            require(stream.read(1) == b'', 'unexpected import data')
            self.write(batch_path(request['anchor_post_id']) + '/request.json', raw)
            self.json(manifest_path(request['anchor_post_id']), manifest)

    def verify_manifest(self, request):
        anchor = request['anchor_post_id']
        manifest = self.load(manifest_path(anchor))
        require(manifest['schema'] == 1 and manifest['source_id'] == request['source_id'] and
                manifest['anchor_post_id'] == anchor, 'invalid input manifest')
        raw = self.read(batch_path(anchor) + '/request.json', 65536)
        require(raw == encode(request) and digest(raw) == manifest['request_hash'],
                'input manifest request mismatch')

    def old_record(self, name):
        try:
            value = self.load(name)
            if isinstance(value, dict):
                return value
        except (OSError, ValueError, RecursionError):
            pass
        return {}

    def history_batch(self, ref, current, page, issues, checksums):
        anchor = ref.partition(':')[0]
        require(valid_id(anchor), 'invalid input batch reference')
        name = batch_path(anchor) + '/request.json'
        request = self.old_record(name)
        manifest = self.old_record(manifest_path(anchor))
        restore = not self.matches(request, ref)
        if restore:
            # Recover a missing request only if the result exactly matches Core.
            request = batch_content(current)
            request['anchor_post_id'] = anchor
            files = manifest.get('files')
            if not isinstance(files, list) or not all(isinstance(item, dict) for item in files):
                return None
            request['files'] = [{k: v for k, v in item.items() if k not in ('status', 'sha256', 'reason')}
                                for item in files]
            for key, field in (('previous_index', 'previous'), ('previous_batch', 'previous_batch'),
                               ('delivered_batches', 'delivered_batches')):
                if page and page.get(field):
                    request[key] = page[field]
            if not self.matches(request, ref):
                return None
        # Legacy request.json omitted run links. A matching batch does not
        # authenticate its predecessor. Leave both original records intact.
        if request.get('previous_index') and not request.get('previous_batch'):
            return None
        validate_request(request)
        require(all(request.get(k) == current.get(k) for k in ('source_id', 'bot_id', 'channel_id', 'root_id')),
                'input history identity mismatch')
        try:
            # The previous receiver compares the original bytes, not just
            # the decoded object. Rewrite only after validating the Core link.
            if restore or self.read(name, 65536) != encode(request):
                self.json(name, request)
                print('Mattermost input request restored', file=sys.stderr)
            self.restore_manifest(request, manifest, issues, checksums)
        except (OSError, ProtocolError):
            # The authenticated predecessor still leads to earlier healthy batches.
            issues.setdefault('unverified_batches', []).append(anchor)
            print('Mattermost input history incomplete: batch unwritable', file=sys.stderr)
        return request

    @staticmethod
    def matches(request, ref):
        try:
            return batch_ref(request) == ref
        except (KeyError, TypeError, ValueError, RecursionError):
            return False

    def restore_manifest(self, request, manifest, issues, checksums):
        anchor = request['anchor_post_id']
        expected = request.get('files') or []
        files = manifest.get('files')
        checksum = digest(encode(request))
        same = (manifest.get('schema') == 1 and manifest.get('source_id') == request['source_id']
                and manifest.get('anchor_post_id') == anchor and manifest.get('request_hash') == checksum
                and isinstance(files, list) and len(files) == len(expected))
        result = []
        for i, original in enumerate(expected):
            entry = files[i] if same and isinstance(files[i], dict) else {}
            if original.get('status') not in (None, '', 'ready'):
                result.append(original)
                continue
            if not all(entry.get(k) == v for k, v in original.items()):
                entry = {}
            if entry.get('status') in ('file_limit_exceeded', 'batch_limit_exceeded', 'download_failed',
                                       'unavailable') and entry.get('reason') != 'cached file unavailable':
                result.append(entry)
                continue
            # Never grant a new download from workspace metadata. Reuse an
            # existing file only under its accepted path and recorded identity.
            cached = None
            try:
                if (isinstance(entry.get('sha256'), str)
                        and re.fullmatch('[a-f0-9]{64}', entry['sha256'])):
                    if self.file_matches(original['path'], original['size_bytes'], entry['sha256'], checksums):
                        cached = dict(original, status='ready', sha256=entry['sha256'])
                else:
                    info = dict(size=original['size_bytes'], mime_type=original['mime'])
                    cached = self.cached(original, info, checksums, checksum)
            except (OSError, TypeError, RecursionError):
                pass
            if not cached and original['file_id'] not in issues.get('unavailable_files', {}):
                print(f'Mattermost historical input file {i + 1}: unavailable', file=sys.stderr)
                issues.setdefault('unavailable_files', {})[original['file_id']] = original['name']
            if not cached:
                # Preserve the expected identity even while the bytes are
                # missing. A later batch may download a different version.
                cached = dict(original, status='unavailable', reason='cached file unavailable')
                if isinstance(entry.get('sha256'), str) and re.fullmatch('[a-f0-9]{64}', entry['sha256']):
                    cached['sha256'] = entry['sha256']
            result.append(cached)
        if not same or files != result:
            self.json(manifest_path(anchor), dict(schema=1, source_id=request['source_id'], anchor_post_id=anchor,
                      request_hash=checksum, files=result))
            print('Mattermost input manifest restored', file=sys.stderr)

    def input_pages(self, run, request, issues, checksums):
        name, seen, pages = index_path(run), set(), []

        def historical(ref, page):
            try:
                old = self.history_batch(ref, request, page, issues, checksums)
                if old:
                    return old
            except (OSError, ProtocolError):
                pass
            issues.setdefault('unverified_batches', []).append(ref.partition(':')[0])
            print('Mattermost input history incomplete: batch unavailable', file=sys.stderr)
            return None

        while True:
            page = index_page(request)
            previous = page['previous']
            for ref in page.get('delivered_batches', []):
                historical(ref, None)
            unavailable = {manifest_path(key) for key in issues.get('unverified_batches', ())}
            page['batches'] = [batch for batch in page['batches'] if batch not in unavailable]
            if previous:
                parts = previous.split('/')
                require(len(parts) == 5 and valid_run(parts[3]) and previous == index_path(parts[3])
                        and previous not in seen and previous != name and request.get('previous_batch'),
                        'invalid input index chain')
            pages.append((name, page))
            if not previous:
                break
            seen.add(name)
            name = previous
            request = historical(page['previous_batch'], self.old_record(name))
            if not request:
                break
        return pages

    def begin_run(self, run, request, checksums=None, recovery=None):
        require(valid_run(run), 'invalid run ID')
        self.verify_manifest(request)
        issues = {}
        pages = self.input_pages(run, request, issues, checksums if checksums is not None else {})
        if 'unavailable_files' in issues:
            issues['unavailable_files'] = [dict(file_id=key, name=name)
                                           for key, name in issues['unavailable_files'].items()]
        # Publish only verified links. An unwritable old page cannot hide
        # its confirmed batches or prevent a new run from starting.
        previous, carry = '', []
        for name, page in reversed(pages):
            page['previous'] = previous
            page['batches'] = carry + page['batches']
            if name == index_path(run):
                self.json(name, page)
            elif self.old_record(name) != page:
                try:
                    self.json(name, page)
                except (ProtocolError, OSError):
                    print('Mattermost input index unavailable: retaining verified batches', file=sys.stderr)
                    carry = page['batches']
                    continue
                print('Mattermost input index restored', file=sys.stderr)
            previous, carry = name, []
        outbox = f'{BASE}/output/{run}/outbox'
        self.mkdir(outbox)
        record = dict(run_id=run, input_index=index_path(run), outbox=outbox, **issues)
        if recovery is not None and len(encode(dict(record, recovery=recovery))) <= 1 << 20:
            record['recovery'] = recovery
        self.json(BASE + '/current-run.json', record)

    def walk(self, name):
        # Keep the directory FD open throughout iteration, including recursive descent.
        with self.parent(name + '/.entry') as (fd, _):
            for leaf in sorted(os.listdir(fd)):
                info = os.stat(leaf, dir_fd=fd, follow_symlinks=False)
                child = name + '/' + leaf
                if stat.S_ISDIR(info.st_mode):
                    yield from self.walk(child)
                else:
                    require(stat.S_ISREG(info.st_mode), 'output must be regular files')
                    yield child, info

    def seal(self, export):
        base = f"{BASE}/output/{export['run_id']}"
        try:
            output = self.load(base + '/sealed/manifest.json', 16384)
            validate_output(output, export)
            return output
        except FileNotFoundError:
            pass
        output = {k: export[k] for k in ('source_id', 'bot_id', 'channel_id', 'session_id', 'run_id')}
        output.update(schema=1, stage='sealed', files=[])
        outbox, temp = base + '/outbox', base + '/.snapshot-' + uuid.uuid4().hex
        self.mkdir(outbox)
        self.mkdir(temp)
        try:
            for name, before in self.walk(outbox):
                require(len(output['files']) < export['limits']['max_output_files'], 'output file count exceeded')
                data = self.read(name, export['limits']['max_output_bytes'])
                with self.parent(name) as (fd, leaf):
                    after = os.stat(leaf, dir_fd=fd, follow_symlinks=False)
                require((before.st_dev, before.st_ino, before.st_size, before.st_mtime_ns) ==
                        (after.st_dev, after.st_ino, after.st_size, after.st_mtime_ns) and
                        data == self.read(name, export['limits']['max_output_bytes']), 'output changed while sealing')
                relative = name[len(outbox) + 1:]
                artifact = dict(artifact_id=digest(encode([export['run_id'], relative, digest(data)])),
                                file_id='', name=safe_name(relative), path='snapshot/' + relative,
                                sha256=digest(data), size_bytes=len(data))
                self.write(temp + '/' + artifact['path'], data)
                output['files'].append(artifact)
            validate_output(output, export)
            self.json(temp + '/manifest.json', output)
            with self.parent(temp) as (fd, leaf):
                os.rename(leaf, 'sealed', src_dir_fd=fd, dst_dir_fd=fd)
                os.fsync(fd)
            return output
        finally:
            self.remove_tree(temp)

    def remove_tree(self, name):
        try:
            with self.parent(name + '/.entry') as (fd, _):
                for leaf in os.listdir(fd):
                    if stat.S_ISDIR(os.stat(leaf, dir_fd=fd, follow_symlinks=False).st_mode):
                        self.remove_tree(name + '/' + leaf)
                    else:
                        os.unlink(leaf, dir_fd=fd)
            with self.parent(name) as (fd, leaf):
                os.rmdir(leaf, dir_fd=fd)
        except FileNotFoundError:
            pass

    def export_output(self, target, export):
        require(all(valid_run(export[k]) for k in ('run_id', 'session_id')) and
                all(valid_id(export[k]) for k in ('bot_id', 'channel_id')) and export['source_id'],
                'invalid export identity')
        base = f"{BASE}/output/{export['run_id']}"
        with self.lock(base + '/.export.lock'):
            output = self.seal(export)
            manifest = base + '/upload-manifest.json'
            try:
                old = self.load(manifest, 16384)
                validate_output(old, export)
                require([f['artifact_id'] for f in old['files']] == [f['artifact_id'] for f in output['files']],
                        'snapshot mismatch')
                output = old
            except FileNotFoundError:
                pass
            output['stage'] = 'uploading'
            self.json(manifest, output)
            for file in output['files']:
                if file.get('file_id'):
                    continue
                data = self.read(base + '/sealed/' + file['path'], export['limits']['max_output_bytes'])
                require(len(data) == file['size_bytes'] and digest(data) == file['sha256'], 'sealed snapshot damaged')
                uploaded = target.upload(export['channel_id'], file['name'], data)
                require(valid_id(uploaded['id']) and uploaded['size'] == file['size_bytes'], 'invalid upload response')
                file['file_id'] = uploaded['id']
                self.json(manifest, output)
            output['stage'] = 'ready'
            validate_output(output, export)
            self.json(manifest, output)
            return output


def validate_output(output, export):
    require(output['schema'] == 1 and all(output[k] == export[k] for k in
            ('source_id', 'bot_id', 'channel_id', 'session_id', 'run_id')) and
            output['stage'] in ('sealed', 'uploading', 'ready') and
            len(output['files']) <= export['limits']['max_output_files'], 'invalid output identity or limits')
    seen = set()
    for file in output['files']:
        path = file['path']
        require(path.startswith('snapshot/') and all(p not in ('', '.', '..') for p in path.split('/'))
                and file['name'] == safe_name(file['name']) and len(file['sha256']) == 64
                and 0 <= file['size_bytes'] <= export['limits']['max_output_bytes']
                and file['artifact_id'] == digest(encode([output['run_id'], path[9:], file['sha256']]))
                and file['artifact_id'] not in seen
                and (output['stage'] != 'ready' or valid_id(file['file_id'])), 'invalid output artifact')
        seen.add(file['artifact_id'])
    require(len(encode(output)) <= 16384, 'output manifest exceeds limit')


def input_reason(failure):
    # This is also emitted in the Core hook receipt: never include response text.
    return failure.stage + ': ' + safe_error(failure.cause)


def transient_read(error):
    if isinstance(error, urllib.error.HTTPError):
        if error.headers and error.headers.get('Retry-After'):
            return False
        return error.code in (408, 502, 503, 504)
    if isinstance(error, urllib.error.URLError):
        error = error.reason
    return (isinstance(error, (TimeoutError, socket.timeout, ConnectionError,
                               http.client.IncompleteRead)) or
            isinstance(error, socket.gaierror) and error.errno == socket.EAI_AGAIN)


def read_input(stage, read, *args):
    for attempt in range(2):
        try:
            return read(*args)
        except (OSError, ValueError, http.client.HTTPException) as error:
            retry = not attempt and transient_read(error)
            if isinstance(error, urllib.error.HTTPError):
                error.close()
            if not retry:
                raise HookFailure(stage, error) from None
            time.sleep(0.2)


def inspect_input(source, request, file, history=None):
    if file['origin'] == 'thread_history':
        with step('file_post'):
            require(history and file['post_id'] in history[1], 'unverified historical input')
    post = read_input('file_post', source.post, file['post_id'])
    with step('file_post'):
        require(isinstance(post, dict) and post.get('id') == file['post_id'] and
                not post.get('delete_at') and post.get('channel_id') == file['channel_id'] and
                file['file_id'] in (post.get('file_ids') or []), 'post attachment association changed')
        if file['origin'] == 'thread_history':
            plan, refs = history
            check_post(post, refs[file['post_id']], plan['author'], request)
        if file['origin'] in ('thread', 'thread_reference', 'thread_history'):
            require(post['channel_id'] == request['channel_id'] and
                    (post.get('root_id') or post['id']) == request['root_id'], 'attachment outside accepted thread')
    # Use the receiver's post-scoped resource. It rechecks access to the post
    # and returns the authoritative association, including the server file ID.
    infos = read_input('post_file_info', source.files, file['post_id'])
    with step('post_file_info'):
        require(isinstance(infos, list), 'invalid post attachment metadata')
        matched = [item for item in infos if isinstance(item, dict) and item.get('id') == file['file_id']]
        require(len(matched) == 1, 'attachment missing or duplicated on post')
        info = matched[0]
        require(info.get('post_id') == file['post_id'] and not info.get('delete_at') and
                (not info.get('channel_id') or info['channel_id'] == file['channel_id']),
                'file attachment association changed')
        require(isinstance(info.get('mime_type'), str) and type(info.get('size')) is int,
                'invalid file metadata')
        if file['origin'] == 'thread_history':
            require(info['size'] == file['size_bytes'] and info['mime_type'] == file['mime']
                    and info['name'] == file['name'] and 0 <= time.time() - plan['observed'] / 1000 < 60,
                    'historical input changed')
    limit = request['limits']['max_image_bytes' if info['mime_type'].startswith('image/') else 'max_file_bytes']
    return info, '' if 0 <= info['size'] <= limit else 'file_limit_exceeded'


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


class Mattermost:
    def __init__(self, base, token):
        self.base = base.rstrip('/') + '/api/v4/'
        self.token = token
        self.http = urllib.request.build_opener(NoRedirect)

    def request(self, path, limit=1 << 20, data=None, content_type=None):
        headers = {'Authorization': 'Bearer ' + self.token}
        if content_type:
            headers['Content-Type'] = content_type
        request = urllib.request.Request(self.base + path, data=data, headers=headers)
        with self.http.open(request, timeout=30) as response:
            raw = response.read(limit + 1)
            require(len(raw) <= limit, 'HTTP response exceeds limit')
            return raw

    def post(self, post_id):
        return json.loads(self.request('posts/' + post_id))

    def files(self, post_id):
        return json.loads(self.request('posts/' + post_id + '/files/info'))

    def download(self, file_id, limit):
        return self.request('files/' + file_id, limit)

    def upload(self, channel, name, data):
        boundary = uuid.uuid4().hex
        filename = name.replace('\\', '\\\\').replace('"', '\\"')
        prefix = (f'--{boundary}\r\nContent-Disposition: form-data; name="channel_id"\r\n\r\n{channel}\r\n'
                  f'--{boundary}\r\nContent-Disposition: form-data; name="files"; filename="{filename}"\r\n'
                  'Content-Type: application/octet-stream\r\n\r\n').encode()
        body = prefix + data + f'\r\n--{boundary}--\r\n'.encode()
        result = json.loads(self.request('files', data=body, content_type='multipart/form-data; boundary=' + boundary))
        require(len(result['file_infos']) == 1, 'invalid upload response')
        return result['file_infos'][0]



def prepare_agent_memory(store):
    names = ('AGENT_MEMORY_URL', 'AGENT_MEMORY_KEY', 'AGENT_MEMORY_CLIENT_B64', 'AGENT_MEMORY_CLIENT_SHA256')
    if not any(os.environ.get(name) for name in names):
        return
    require(all(os.environ.get(name) for name in names), 'common memory service incomplete')
    code = base64.b64decode(os.environ['AGENT_MEMORY_CLIENT_B64'], validate=True)
    require(len(code) <= 20000 and hashlib.sha256(code).hexdigest() == os.environ['AGENT_MEMORY_CLIENT_SHA256'],
            'common memory client checksum mismatch')
    store.write('.agent-memory/memory.py', code)
    store.json('.agent-memory/current-run.json', {
        'session_id': os.environ['ORPHEUS_SESSION_ID'], 'run_id': os.environ['ORPHEUS_RUN_ID']})


def check_source(source, request, plan):
    # The receiver has already checked the signed roster, authority and input.
    # Only current, independently readable MM posts can supply text or references.
    channel, root, bot = request['channel_id'], request['root_id'], request['bot_id']
    conversation = request['source_id'] + ':channel:' + channel + ':thread:' + root
    author = plan['author']
    require(0 <= time.time() - plan['observed'] / 1000 < 60, 'recovery observation expired')
    require(plan['conversation_id'] == conversation and plan['anchor'] == request['anchor_post_id']
            and valid_id(author) and author != bot and valid_id(channel) and valid_id(root)
            and plan['source'] == request['source_id'] == digest((source.base.removesuffix('/api/v4/') + '\n' + bot).encode())[:32],
            'recovery binding mismatch')
    return author


def check_post(post, ref, actor, request):
    pid = ref['post_id']
    props = post.get('props') or {}
    require(post['id'] == pid and post['channel_id'] == request['channel_id']
            and (post.get('root_id') or pid) == request['root_id']
            and post['user_id'] == actor and not post['delete_at'] and not post.get('type')
            and 'from_webhook' not in props and 'attachments' not in props
            and post['edit_at'] == ref['edit_at'] and digest(post['message'].encode()) == ref['sha256']
            and (post.get('file_ids') or []) == ref.get('files', []), 'recovery post changed')


def history_files(source, request):
    # The receiver has already verified both assignments. Read the channel
    # and its complete roster again even if there is no transcript to restore.
    plan = json.loads(os.environ['MM_HISTORY_FILES'])
    author = check_source(source, request, plan)
    require((plan['channel_type'] in ('O', 'P') and valid_id(plan['team'])) or
            (plan['channel_type'] in ('D', 'G') and plan['team'] == ''), 'unproved team')
    anchor, *refs = plan['current']
    require(anchor['post_id'] == plan['anchor'] and valid_id(plan['anchor']), 'wrong file anchor')
    check_post(source.post(plan['anchor']), anchor, author, request)
    indexed = {ref['post_id']: ref for ref in refs}
    require(plan['anchor'] not in indexed and len(indexed) == len(refs), 'ambiguous file source')
    verify_recovery_audience(source, request['channel_id'], plan)
    return plan, indexed


def read_recovery(source, request, plan):
    channel, bot = request['channel_id'], request['bot_id']
    author = check_source(source, request, plan)
    seen = set()

    def checked(ref, actor):
        pid = ref['post_id']
        require(valid_id(pid) and pid not in seen, 'ambiguous recovery post')
        seen.add(pid)
        post = source.post(pid)
        check_post(post, ref, actor, request)
        return post

    require(plan['current'][0]['post_id'] == plan['anchor'], 'wrong recovery anchor')
    for ref in plan['current']:
        checked(ref, author)
    turns = []
    for group in plan['turns']:
        require(valid_run(group['request_id']) and valid_run(group['run_id']) and group['inputs'],
                'missing recovery identity')
        turn = dict(request_id=group['request_id'], run_id=group['run_id'], inputs=[], results=[])
        for ref in group['inputs']:
            post = checked(ref, author)
            turn['inputs'].append(dict(post_id=post['id'], text=post['message'], files=ref.get('files', [])))
        # Published references only. Never copy a reply body, artifact bytes or
        # an authorization to repeat an external action from the previous run.
        for ref in group.get('results', []):
            result = checked(ref, bot)
            files = []
            for fid in ref.get('files', []):
                info, status = inspect_input(source, request, dict(post_id=result['id'], file_id=fid,
                                                                  channel_id=channel, origin='thread'))
                require(not status and info['id'] == fid, 'result attachment unavailable')
                files.append(fid)
            turn['results'].append(dict(post_id=result['id'], sha256=ref['sha256'], file_ids=files))
        turns.append(turn)
    require(turns and len({t['request_id'] for t in turns}) == len(turns)
            and len({t['run_id'] for t in turns}) == len(turns), 'duplicate recovery request')
    verify_recovery_audience(source, channel, plan)
    return dict(version=1, conversation_id=plan['conversation_id'], request_id=turns[0]['request_id'], turns=turns)


def finish_recovery(recovery, report, plan):
    ready = {(f['post_id'], f['file_id']): f for f in report['files'] if f.get('status') == 'ready'}
    for turn in recovery['turns']:
        complete = bool(turn['results'])
        for item in turn['inputs']:
            files = []
            for fid in item['files']:
                file = ready.get((item['post_id'], fid))
                if file is None:
                    complete = False
                else:
                    files.append(dict(file_id=fid, path=file['path'], sha256=file['sha256']))
            item['files'] = files
        turn.update(state='confirmed' if complete else 'unknown', next_step='reuse' if complete else 'reconcile')
    complete = all(t['state'] == 'confirmed' for t in recovery['turns'])
    recovery.update(state='confirmed' if complete else 'unknown', next_step='reuse' if complete else 'reconcile')
    if 0 <= time.time() - plan['observed'] / 1000 < 60:
        return recovery
    return None


def verify_recovery_audience(source, channel, plan):
    # Compare the live native membership with the receiver's final observation.
    prefix = 'channels/' + channel
    ch = json.loads(source.request(prefix))
    require(ch['id'] == channel and not ch['delete_at'] and ch['type'] == plan['channel_type']
            and ch['team_id'] == plan['team'] and (ch['shared'] is None or ch['shared'] is False)
            and ch['type'] in ('D', 'G', 'P', 'O'), 'recovery channel changed')
    team = ch['type'] == 'O'
    if team:
        require(valid_id(plan['team']), 'missing recovery team')
        prefix = 'teams/' + plan['team']

    def count():
        stats = json.loads(source.request(prefix + '/stats'))
        if team:
            require(stats['team_id'] == plan['team'], 'recovery team mismatch')
        return stats['active_member_count' if team else 'member_count']

    expected = plan['count']
    require(0 < expected == count() <= 4096, 'recovery roster changed')
    actual = []
    for page in range(expected // 200 + 1):
        batch = json.loads(source.request(prefix + '/members?page=%d&per_page=200' % page +
                                          ('&exclude_deleted_users=true' if team else '')))
        require(isinstance(batch, list) and len(batch) <= 200, 'invalid recovery roster')
        for member in batch:
            require(member['team_id' if team else 'channel_id'] == (plan['team'] if team else channel)
                    and not member.get('delete_at'), 'recovery member changed')
            actual.append(member['user_id'])
        if len(batch) < 200:
            break
    require(count() == len(actual) == len(set(actual)) == expected and
            digest(encode(sorted(actual))) == plan['members'], 'recovery roster changed')
    require(0 <= time.time() - plan['observed'] / 1000 < 60, 'recovery observation expired')


def main(command):
    with step('workspace_access'):
        store = Store(os.environ['ORPHEUS_WORKSPACE_PATH'])
    try:
        if command == 'import-input':
            with step('import_configuration'):
                timeout = float(os.environ.get('MM_IMPORT_TIMEOUT', '120'))
                require(timeout > 0, 'invalid import timeout')
            def expired(_signum, _frame):
                raise TimeoutError('import timed out')
            signal.signal(signal.SIGALRM, expired)
            signal.setitimer(signal.ITIMER_REAL, timeout)
            try:
                with step('input_import'):
                    store.import_input(sys.stdin.buffer)
            finally:
                signal.setitimer(signal.ITIMER_REAL, 0)
            return
        with step('input_request'):
            raw = os.environ['MM_INPUT_MANIFEST']
            require(len(raw.encode()) <= 65536, 'input request exceeds ENV limit')
            request = json.loads(raw)
            validate_request(request)
        with step('mattermost_configuration'):
            source = Mattermost(os.environ['MM_BASE_URL'], os.environ[os.environ['MM_TOKEN_ENV']])
        with step('bot_verification'):
            bot = json.loads(source.request('users/me'))
            require(bot['id'] == os.environ['MM_EXPECTED_BOT_ID'], 'mattermost bot identity mismatch')
        with step('input_identity'):
            require(request['source_id'] == os.environ['MM_SOURCE_ID'] and
                    request['channel_id'] == os.environ['MM_CHANNEL_ID'], 'input request identity mismatch')
        if command == 'prepare-input':
            checksums = {}
            with step('agent_memory_context'):
                prepare_agent_memory(store)
            recovery, excluded = None, set()
            if raw_plan := os.environ.get('MM_RECOVERY_PLAN'):
                try:
                    plan = json.loads(raw_plan)
                    recovery = read_recovery(source, request, plan)
                except (KeyError, ValueError, TypeError, IndexError, AttributeError, RecursionError,
                        OverflowError, OSError, http.client.HTTPException, HookFailure):
                    # Suppress stale inputs without exposing their content in diagnostics.
                    excluded = {f['post_id'] for f in request.get('files') or [] if f['origin'] == 'thread_history'}
                    print('Mattermost recovery unavailable', file=sys.stderr)
            with step('input_preparation'):
                report = store.prepare(source, request, checksums, excluded)
                for index, file in enumerate(report['files']):
                    if file.get('reason'):
                        print(f"Mattermost input file {index + 1}: {file['reason']}", file=sys.stderr)
            with step('run_initialization'):
                if recovery is not None:
                    recovery = finish_recovery(recovery, report, plan)
                store.begin_run(os.environ['ORPHEUS_RUN_ID'], request, checksums, recovery)
        elif command == 'export-output':
            with step('output_export'):
                output = store.export_output(source, dict(source_id=request['source_id'], bot_id=bot['id'],
                    channel_id=request['channel_id'], session_id=os.environ['ORPHEUS_SESSION_ID'],
                    run_id=os.environ['ORPHEUS_RUN_ID'], limits=request['limits']))
            with step('output_result'):
                print(encode(output).decode())
        else:
            raise ValueError('unknown file command')
    finally:
        store.close()


if __name__ == '__main__':
    try:
        main(sys.argv[1])
    except Exception as error:
        report_failure(error)
        sys.exit(1)
