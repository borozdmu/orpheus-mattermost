"""Offline file protocol regression tests; no external services or credentials."""
import contextlib
import io
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import threading
import unittest
import urllib.error
from unittest.mock import Mock, patch
import uuid
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from email.parser import BytesParser
from email.policy import default

import files as f

ID, FILE = 'a' * 26, 'b' * 26


def request():
    return dict(schema=1, bot_id=ID, source_id='chat', channel_id=ID, root_id=ID,
                anchor_post_id=ID, files=[dict(post_id=ID, file_id=FILE, channel_id=ID,
                origin='thread', name='image.png', path=f'{f.BASE}/input/files/{FILE}/image.png',
                size_bytes=3, mime='image/png')], limits=dict(max_per_post=5, max_file_bytes=100,
                max_image_bytes=100, max_batch_bytes=100, max_output_files=5, max_output_bytes=100))


class Source:
    def __init__(self):
        self.data = b'png'
        self.downloads = 0
        self.uploads = []
        self.denied = False
        self.fail_at = 0
        self.channel = ID
        self.file_post = ID

    def post(self, _id):
        if self.denied:
            raise OSError('denied')
        return dict(id=ID, channel_id=self.channel, file_ids=[FILE])

    def files(self, _id):
        return [dict(id=FILE, post_id=self.file_post, mime_type='image/png', size=len(self.data))]

    def download(self, _id, _limit):
        self.downloads += 1
        return self.data

    def upload(self, _channel, name, data):
        self.uploads.append((name, data))
        if len(self.uploads) == self.fail_at:
            raise OSError('lost response')
        return dict(id=FILE, size=len(data))


class FilesTest(unittest.TestCase):
    def setUp(self):
        home = tempfile.TemporaryDirectory()
        self.addCleanup(home.cleanup)
        self.temp = tempfile.TemporaryDirectory(dir=home.name)
        self.addCleanup(self.temp.cleanup)
        self.store = f.Store(self.temp.name)
        self.addCleanup(self.store.close)
        self.source = Source()
        self.req = request()
        self.run = str(uuid.uuid4())

    def export(self):
        return dict(source_id='chat', bot_id=ID, channel_id=ID, session_id=str(uuid.uuid4()),
                    run_id=self.run, limits=self.req['limits'])

    def outbox(self, name='report.txt', data=b'abc'):
        path = f'{f.BASE}/output/{self.run}/outbox/{name}'
        self.store.write(path, data)
        return path

    def payload(self, data=b'png', size=3):
        file = dict(self.req['files'][0], status='ready', sha256=f.digest(b'png'), size_bytes=size)
        return f.encode(self.req) + b'\n' + f.encode(file) + b'\n' + data

    def test_prepare_cache_restore_and_conflict(self):
        for _ in range(2):
            self.assertEqual(self.store.prepare(self.source, self.req)['files'][0]['status'], 'ready')
        self.assertEqual(self.source.downloads, 1)
        self.store.write(self.req['files'][0]['path'], b'bad')
        self.store.prepare(self.source, self.req)
        self.assertEqual(self.source.downloads, 2)
        self.req['files'][0]['origin'] = 'link'
        with self.assertRaisesRegex(ValueError, 'conflict'):
            self.store.prepare(self.source, self.req)

    def test_restore_checks_original_digest_before_saving(self):
        file = self.req['files'][0]
        file['sha256'] = f.digest(b'png')
        self.source.data = b'bad'
        result = self.store.prepare(self.source, self.req)['files'][0]
        self.assertEqual(result['status'], 'download_failed')
        self.assertEqual(result['sha256'], file['sha256'])
        self.assertFalse((Path(self.temp.name) / file['path']).exists())
        self.source.data = b'png'
        self.assertEqual(self.store.prepare(self.source, self.req)['files'][0]['status'], 'ready')
        self.assertEqual(self.store.read(file['path'], 3), b'png')

    def test_restore_rejects_cache_with_different_digest(self):
        self.source.data = b'bad'
        self.store.prepare(self.source, self.req)
        self.req['anchor_post_id'] = 'c' * 26
        self.source.data = b'png'
        self.req['files'][0]['sha256'] = f.digest(self.source.data)
        result = self.store.prepare(self.source, self.req)['files'][0]
        self.assertEqual(self.source.downloads, 2)
        self.assertEqual(result['status'], 'ready')
        self.assertEqual(self.store.read(result['path'], 3), b'png')

    def test_symlinks_traversal_and_special_files(self):
        os.symlink(self.temp.name, Path(self.temp.name) / '.orpheus')
        with self.assertRaises(OSError):
            self.store.prepare(self.source, self.req)
        for path in ('../escape', '/absolute', 'a//b', 'a/./b'):
            with self.assertRaises(ValueError):
                self.store.write(path, b'no')
        os.mkfifo(Path(self.temp.name) / 'pipe')
        with self.assertRaises(ValueError):
            self.store.read('pipe', 10)
        self.assertEqual(f.safe_name('../../тест.png'), 'тест.png')
        self.assertLessEqual(len(f.safe_name('т' * 200).encode()), 180)

    def test_limits_and_access_on_cached_file(self):
        self.store.prepare(self.source, self.req)
        self.req['anchor_post_id'] = 'c' * 26
        self.source.denied = True
        self.assertEqual(self.store.prepare(self.source, self.req)['files'][0]['status'], 'unavailable')
        self.assertEqual(self.source.downloads, 1)
        self.source.denied = False
        self.source.data = b'larger'
        self.req['limits']['max_batch_bytes'] = 4
        self.req['anchor_post_id'] = 'd' * 26
        self.assertEqual(self.store.prepare(self.source, self.req)['files'][0]['status'], 'batch_limit_exceeded')
        self.req['limits']['max_image_bytes'] = 1
        self.req['anchor_post_id'] = 'e' * 26
        self.assertEqual(self.store.prepare(self.source, self.req)['files'][0]['status'], 'file_limit_exceeded')

    def test_scoped_metadata_denials_and_faults_are_distinct(self):
        error = lambda code: urllib.error.HTTPError('private-path', code, 'private-body', {}, None)
        for code in (301, 401, 403, 404):
            with self.subTest(code=code):
                self.source.files = Mock(side_effect=error(code))
                report = self.store.prepare(self.source, self.req)['files'][0]
                self.assertEqual(report['status'], 'unavailable')
                self.assertEqual(report['reason'], f'post_file_info: HTTPError: HTTP {code}')
                self.source.files.assert_called_once_with(ID)
        self.assertEqual(self.source.downloads, 0)
        self.source.files = Mock(side_effect=[error(503), Source().files(ID)])
        with patch.object(f.time, 'sleep'):
            self.assertEqual(self.store.prepare(self.source, self.req)['files'][0]['status'], 'ready')
        self.assertEqual(self.source.files.call_count, 2)

    def test_thread_rebinding_and_hidden_metadata_do_not_use_cached_bytes(self):
        self.store.prepare(self.source, self.req)
        post, info = Source().post(ID), Source().files(ID)[0]
        for patchpost, infos, reason in (
            ({'root_id': 'd' * 26}, [info], 'outside accepted thread'),
            ({'id': FILE}, [info], 'association changed'),
            ({'file_ids': []}, [info], 'association changed'),
            ({}, [], 'missing or duplicated'),
            ({}, [info, info], 'missing or duplicated'),
            ({}, [dict(info, channel_id=FILE)], 'association changed'),
            ({}, [dict(info, delete_at=1)], 'association changed'),
        ):
            with self.subTest(reason=reason):
                self.source.post = Mock(return_value=dict(post, **patchpost))
                self.source.files = Mock(return_value=infos)
                file = self.store.prepare(self.source, self.req)['files'][0]
                self.assertEqual(file['status'], 'unavailable')
                self.assertIn(reason, file['reason'])
        self.assertEqual(self.source.downloads, 1)

    def test_download_denial_then_new_permitted_batch(self):
        error = urllib.error.HTTPError('private-url', 403, 'private-body', {}, None)
        self.source.download = Mock(side_effect=error)
        file = self.store.prepare(self.source, self.req)['files'][0]
        self.assertEqual(file['reason'], 'file_download: HTTPError: HTTP 403')
        self.source.download.assert_called_once()
        self.source.download = Mock(return_value=b'png')
        ready = self.store.prepare(self.source, self.req)['files'][0]
        self.assertEqual(ready['sha256'], f.digest(b'png'))
        self.assertNotIn('reason', ready)

    def test_twenty_input_files_and_overflow(self):
        ids = [f'{i:026d}' for i in range(21)]
        original = self.req['files'][0]
        self.req['files'] = [dict(original, file_id=file_id,
                                 path=f'{f.BASE}/input/files/{file_id}/image.png')
                             for file_id in ids]
        self.req['limits']['max_per_post'] = 20
        self.source.post = lambda _id: dict(id=ID, channel_id=ID, file_ids=ids)
        self.source.files = lambda _id: [dict(id=i, post_id=ID, mime_type='image/png', size=3) for i in ids]
        result = self.store.prepare(self.source, self.req)
        self.assertEqual([file['status'] for file in result['files']],
                         ['ready'] * 20 + ['file_limit_exceeded'])
        self.assertEqual(self.source.downloads, 20)

    def test_twenty_output_files_and_overflow(self):
        self.req['limits']['max_output_files'] = 20
        for i in range(20):
            self.outbox(f'{i:02d}.txt')
        result = self.store.export_output(self.source, self.export())
        self.assertEqual(len(result['files']), 20)
        self.assertEqual(len(self.source.uploads), 20)
        self.run = str(uuid.uuid4())
        self.source.uploads.clear()
        for i in range(21):
            self.outbox(f'{i:02d}.txt')
        with self.assertRaisesRegex(ValueError, 'output file count exceeded'):
            self.store.export_output(self.source, self.export())
        self.assertEqual(self.source.uploads, [])

    def test_link_channel_and_post_association(self):
        self.req['files'][0]['origin'] = 'linked_thread'
        self.source.channel = 'c' * 26
        self.req['files'][0]['channel_id'] = self.source.channel
        self.assertEqual(self.store.prepare(self.source, self.req)['files'][0]['status'], 'ready')
        self.source.denied = True
        self.req['anchor_post_id'] = 'd' * 26
        self.assertEqual(self.store.prepare(self.source, self.req)['files'][0]['status'], 'unavailable')
        self.source.denied = False
        self.req['files'][0]['channel_id'] = ID
        self.req['anchor_post_id'] = 'e' * 26
        self.assertEqual(self.store.prepare(self.source, self.req)['files'][0]['status'], 'unavailable')
        self.req['files'][0]['channel_id'] = self.source.channel
        self.source.file_post = 'x' * 26
        self.req['anchor_post_id'] = 'f' * 26
        self.assertEqual(self.store.prepare(self.source, self.req)['files'][0]['status'], 'unavailable')

    def test_continuation_and_import_isolation(self):
        self.store.prepare(self.source, self.req)
        self.store.begin_run(self.run, self.req)
        current = self.store.read(f.BASE + '/current-run.json', 4096)
        previous = f.batch_ref(self.req)
        self.req['anchor_post_id'] = 'c' * 26
        self.store.import_input(io.BytesIO(self.payload()))
        self.assertEqual(current, self.store.read(f.BASE + '/current-run.json', 4096))
        clarification = f.batch_ref(self.req)
        self.req['anchor_post_id'] = 'd' * 26
        self.req['previous_index'] = f.index_path(self.run)
        self.req['previous_batch'] = previous
        self.req['delivered_batches'] = [clarification]
        self.store.write(f.manifest_path('c' * 26), b'not JSON')
        self.store.prepare(self.source, self.req)
        next_run = str(uuid.uuid4())
        with contextlib.redirect_stderr(io.StringIO()) as log:
            self.store.begin_run(next_run, self.req)
        self.assertIn('manifest restored', log.getvalue())
        page = self.store.load(f.index_path(next_run))
        self.assertEqual(page['previous'], f.index_path(self.run))
        self.assertEqual(page['batches'], [f.manifest_path('c' * 26), f.manifest_path('d' * 26)])
        self.assertEqual(self.store.load(f.manifest_path('c' * 26))['files'][0]['status'], 'ready')
        self.assertEqual(self.source.downloads, 1)

    def test_recover_previous_index_before_new_run(self):
        self.store.prepare(self.source, self.req)
        self.store.begin_run(self.run, self.req)
        previous = f.index_path(self.run)
        page = self.store.load(previous)
        new = dict(self.req, anchor_post_id='c' * 26, files=[], previous_index=previous,
                   previous_batch=f.batch_ref(self.req))
        self.store.prepare(self.source, new)
        for data in (None, b'not JSON', f.encode(dict(page, previous=previous)),
                     f.encode(dict(page, batches=[]))):
            with self.subTest(data=data):
                if data is None:
                    (Path(self.temp.name) / previous).unlink()
                else:
                    self.store.write(previous, data)
                run = str(uuid.uuid4())
                with contextlib.redirect_stderr(io.StringIO()) as log:
                    self.store.begin_run(run, new)
                self.assertIn('index restored', log.getvalue())
                self.assertEqual(self.store.load(previous), page)
                self.assertEqual(self.store.load(f.index_path(run))['previous'], previous)
                self.assertEqual(self.store.read(self.req['files'][0]['path'], 3), b'png')
                self.assertEqual(self.source.downloads, 1)

    def continue_run(self, previous, request, anchor, files=None):
        new = dict(request, anchor_post_id=anchor, files=files or [], previous_index=f.index_path(previous),
                   previous_batch=f.batch_ref(request))
        new.pop('delivered_batches', None)
        run = str(uuid.uuid4())
        self.store.prepare(self.source, new)
        with contextlib.redirect_stderr(io.StringIO()) as log:
            self.store.begin_run(run, new)
        current = self.store.load(f.BASE + '/current-run.json')
        self.assertEqual(current['run_id'], run)
        return run, new, current, log.getvalue()

    def test_repair_middle_request_and_older_index_without_following_forged_pointers(self):
        self.store.prepare(self.source, self.req)
        self.store.begin_run(self.run, self.req)
        run, second, _, _ = self.continue_run(self.run, self.req, 'c' * 26, self.req['files'])
        middle = f.batch_path('c' * 26) + '/request.json'
        self.store.json(middle, dict(second, previous_index='../../outside', previous_batch='forged'))
        self.store.json(f.index_path(self.run), dict(schema=1, previous='../../outside', batches=[]))
        _, _, current, log = self.continue_run(run, second, 'd' * 26)
        self.assertIn('request restored', log)
        self.assertIn('index restored', log)
        self.assertEqual(self.store.load(middle), second)
        self.assertEqual(self.store.load(f.index_path(self.run))['batches'], [f.manifest_path(ID)])
        self.assertNotIn('unavailable_files', current)
        self.assertEqual(self.source.downloads, 1)

    def test_missing_manifest_isolates_one_missing_file_and_preserves_new_files(self):
        ids = [FILE, 'x' * 26, 'y' * 26]
        def attachment(i):
            name = f'private-{i}.png'
            return dict(request()['files'][0], file_id=ids[i], name=name,
                        path=f'{f.BASE}/input/files/{ids[i]}/{name}')
        self.source.post = Mock(return_value=dict(id=ID, channel_id=ID, file_ids=ids))
        self.source.files = Mock(return_value=[dict(id=i, post_id=ID, mime_type='image/png', size=3) for i in ids])
        self.req['files'] = [attachment(0), attachment(1)]
        self.store.prepare(self.source, self.req)
        self.store.begin_run(self.run, self.req)
        (Path(self.temp.name) / f.manifest_path(ID)).unlink()
        (Path(self.temp.name) / attachment(1)['path']).unlink()
        _, _, current, log = self.continue_run(self.run, self.req, 'c' * 26, [attachment(2)])
        self.assertEqual(self.source.downloads, 3)
        self.assertEqual(self.source.post.call_count, 3)
        self.assertNotIn('private-', log)
        self.assertIn('file 2', log)
        self.assertEqual(current['unavailable_files'], [dict(file_id=ids[1], name='private-1.png')])
        restored = self.store.load(f.manifest_path(ID))['files']
        self.assertEqual([item['status'] for item in restored], ['ready', 'unavailable'])
        for i in (0, 2):
            self.assertEqual(self.store.read(attachment(i)['path'], 3), b'png')

    def test_untrusted_or_unwritable_old_page_cannot_break_new_run(self):
        self.store.prepare(self.source, self.req)
        self.store.begin_run(self.run, self.req)
        target = Path(self.temp.name) / 'outside'
        target.write_bytes(b'untouched')
        old = Path(self.temp.name) / f.index_path(self.run)
        old.unlink()
        old.symlink_to(target)
        run, second, _, log = self.continue_run(self.run, self.req, 'c' * 26)
        self.assertTrue(log)
        self.assertEqual(target.read_bytes(), b'untouched')
        page = self.store.load(f.index_path(run))
        self.assertEqual(page['previous'], '')
        self.assertEqual(page['batches'], [f.manifest_path(ID), f.manifest_path('c' * 26)])
        self.store.json(f.batch_path('c' * 26) + '/request.json', dict(second, previous_index='../../other'))
        self.store.write(f.manifest_path('c' * 26), b'broken')
        run, _, current, log = self.continue_run(run, second, 'd' * 26)
        self.assertIn('incomplete', log)
        self.assertEqual(current['unverified_batches'], ['c' * 26])
        self.assertEqual(self.store.load(f.index_path(run))['previous'], '')
        self.assertEqual(self.source.downloads, 1)

    def test_fake_batch_and_failed_file_cannot_extend_access(self):
        self.store.prepare(self.source, self.req)
        self.store.begin_run(self.run, self.req)
        other = dict(self.req, anchor_post_id='x' * 26)
        self.store.prepare(self.source, other)
        self.store.json(f.index_path(self.run), dict(schema=1, previous='', batches=[f.manifest_path('x' * 26)]))
        original = self.store.load(f.manifest_path(ID))
        self.store.json(f.manifest_path(ID), dict(original, files=[dict(original['files'][0], path='../../outside')]))
        self.source.denied = True
        _, _, current, _ = self.continue_run(self.run, self.req, 'c' * 26, self.req['files'])
        self.assertEqual(self.store.load(f.index_path(self.run))['batches'], [f.manifest_path(ID)])
        self.assertEqual(self.store.load(f.manifest_path(ID)), original)
        denied = self.store.load(f.manifest_path('c' * 26))['files'][0]
        self.assertEqual(denied['status'], 'unavailable')
        self.assertEqual(self.source.downloads, 1)
        self.assertNotIn('unverified_batches', current)

    def test_bad_manifest_link_does_not_detach_earlier_batches(self):
        self.store.prepare(self.source, self.req)
        self.store.begin_run(self.run, self.req)
        run, second, _, _ = self.continue_run(self.run, self.req, 'c' * 26)
        bad = Path(self.temp.name) / f.manifest_path('c' * 26)
        bad.unlink()
        bad.symlink_to(Path(self.temp.name) / f.manifest_path(ID))
        _, _, current, log = self.continue_run(run, second, 'd' * 26)
        self.assertIn('incomplete', log)
        self.assertEqual(current['unverified_batches'], ['c' * 26])
        self.assertEqual(self.store.load(f.index_path(run))['previous'], f.index_path(self.run))
        self.assertEqual(self.store.load(f.manifest_path(ID))['files'][0]['status'], 'ready')
        self.assertTrue(bad.is_symlink())

    def test_legacy_previous_index_stays_untouched_and_stops_only_history(self):
        self.store.prepare(self.source, self.req)
        self.store.begin_run(self.run, self.req)
        # Before batch references, Core kept previous_index but request.json
        # contained only the frozen batch. Only the index page held the link.
        anchor, old_run = 'c' * 26, str(uuid.uuid4())
        frozen = dict(self.req, anchor_post_id=anchor)
        accepted = dict(frozen, previous_index=f.index_path(self.run))
        self.store.prepare(self.source, frozen)
        self.store.json(f.index_path(old_run), dict(schema=1, previous=accepted['previous_index'],
                                                  batches=[f.manifest_path(anchor)]))
        old_request = f.batch_path(anchor) + '/request.json'
        names = [old_request, f.manifest_path(anchor), f.index_path(old_run), f.index_path(self.run),
                 f.batch_path(ID) + '/request.json', f.manifest_path(ID), self.req['files'][0]['path'],
                 f'{f.BASE}/input/files/{FILE}/cache.json']
        before = {name: self.store.read(name, 65536) for name in names}
        self.assertEqual(before[old_request], f.encode(frozen))
        self.assertEqual(self.store.load(f.manifest_path(anchor))['request_hash'], f.digest(before[old_request]))
        with patch.object(self.store, 'read', wraps=self.store.read) as read:
            run, _, current, log = self.continue_run(old_run, accepted, 'd' * 26)
        self.assertNotIn(f.index_path(self.run), [call.args[0] for call in read.call_args_list])
        self.assertEqual(before, {name: self.store.read(name, 65536) for name in names})
        self.assertIn('input history incomplete', log)
        self.assertNotIn('request restored', log)
        self.assertEqual(current['unverified_batches'], [anchor])
        page = self.store.load(f.index_path(run))
        self.assertEqual(page['previous'], '')
        self.assertEqual(page['batches'], [f.manifest_path('d' * 26)])

    def test_prior_hook_can_verify_continuation_after_update_and_repair(self):
        self.store.prepare(self.source, self.req)
        self.store.begin_run(self.run, self.req)
        anchor = 'c' * 26
        run, request, _, _ = self.continue_run(self.run, self.req, anchor)
        name = f.manifest_path(anchor)
        raw = self.store.read(f.batch_path(anchor) + '/request.json', 65536)
        self.assertEqual(raw, f.encode(request))
        # The previous hook checks the digest of every stored request verbatim.
        self.assertEqual(self.store.load(name)['request_hash'], f.digest(raw))
        self.store.write(name, b'broken')
        self.continue_run(run, request, 'd' * 26)
        self.assertEqual(self.store.load(name)['request_hash'], f.digest(raw))
        self.assertEqual(self.source.downloads, 1)

    def test_intact_indexes_check_shared_file_once_per_run(self):
        self.store.prepare(self.source, self.req)
        self.store.begin_run(self.run, self.req)
        run, prior, _, _ = self.continue_run(self.run, self.req, 'c' * 26, self.req['files'])
        path = self.req['files'][0]['path']
        for anchor, data, status in (('d', b'png', 'ready'), ('e', b'bad', 'unavailable')):
            with self.subTest(status=status):
                self.store.write(path, data)
                with patch.object(self.store, 'read', wraps=self.store.read) as read:
                    run, prior, current, log = self.continue_run(run, prior, anchor * 26)
                for batch in (ID, 'c' * 26):
                    self.assertEqual(self.store.load(f.manifest_path(batch))['files'][0]['status'], status)
                self.assertEqual(sum(call.args[0] == path for call in read.call_args_list), 1)
                if status == 'unavailable':
                    self.assertEqual(current['unavailable_files'], [dict(file_id=FILE, name='image.png')])
                    self.assertIn('unavailable', log)
        self.assertEqual(self.source.downloads, 1)

    def test_shared_file_is_compared_to_each_recorded_digest(self):
        self.store.prepare(self.source, self.req)
        self.store.begin_run(self.run, self.req)
        run, prior, _, _ = self.continue_run(self.run, self.req, 'c' * 26, self.req['files'])
        old = self.store.load(f.manifest_path(ID))
        old['files'][0]['sha256'] = f.digest(b'bad')
        self.store.json(f.manifest_path(ID), old)
        new = dict(prior, anchor_post_id='d' * 26, previous_index=f.index_path(run), previous_batch=f.batch_ref(prior))
        checksums = {}
        with patch.object(self.store, 'read', wraps=self.store.read) as read, contextlib.redirect_stderr(io.StringIO()):
            self.store.prepare(self.source, new, checksums)
            self.store.begin_run(str(uuid.uuid4()), new, checksums)
        self.assertEqual(sum(call.args[0] == self.req['files'][0]['path'] for call in read.call_args_list), 1)
        for batch, status in ((ID, 'unavailable'), ('c' * 26, 'ready'), ('d' * 26, 'ready')):
            self.assertEqual(self.store.load(f.manifest_path(batch))['files'][0]['status'], status)

    def test_same_size_changed_file_is_not_restored_as_ready(self):
        self.store.prepare(self.source, self.req)
        self.store.begin_run(self.run, self.req)
        self.store.write(self.req['files'][0]['path'], b'bad')
        self.store.write(f.index_path(self.run), b'bad')
        run, second, current, _ = self.continue_run(self.run, self.req, 'c' * 26)
        self.assertEqual(current['unavailable_files'], [dict(file_id=FILE, name='image.png')])
        self.assertEqual(self.store.load(f.manifest_path(ID))['files'][0]['status'], 'unavailable')
        self.assertEqual(self.source.downloads, 1)
        _, _, current, _ = self.continue_run(run, second, 'd' * 26, self.req['files'])
        self.assertNotIn('unavailable_files', current)
        self.assertEqual(self.store.read(self.req['files'][0]['path'], 3), b'png')
        self.assertEqual(self.source.downloads, 2)

    def test_restored_request_uses_exact_bytes_for_previous_receiver(self):
        self.store.prepare(self.source, self.req)
        self.store.begin_run(self.run, self.req)
        name = f.batch_path(ID) + '/request.json'
        self.store.write(name, f.encode(self.req) + b'\n')
        self.continue_run(self.run, self.req, 'c' * 26)
        self.store.verify_manifest(self.req)

    def test_missing_denied_batch_cannot_borrow_earlier_success(self):
        self.store.prepare(self.source, self.req)
        self.store.begin_run(self.run, self.req)
        self.source.files = Mock(side_effect=urllib.error.HTTPError('private', 403, 'denied', {}, None))
        run, denied, _, _ = self.continue_run(self.run, self.req, 'b' * 26, self.req['files'])
        path = f.manifest_path('b' * 26)
        before = self.store.load(path)
        self.assertEqual(before['files'][0]['status'], 'unavailable')
        for data in (None, b'{', f.encode(dict(before, request_hash='0' * 64))):
            if data is None:
                (Path(self.temp.name) / path).unlink()
            else:
                self.store.write(path, data)
            self.continue_run(run, denied, 'c' * 26)
            self.assertEqual(self.store.load(path)['files'][0]['status'], 'unavailable')
            self.assertEqual(self.store.load(f.manifest_path(ID))['files'][0]['status'], 'ready')
        self.assertEqual(self.source.downloads, 1)

    def test_replaced_bytes_do_not_become_a_previous_batches_file(self):
        self.store.prepare(self.source, self.req)
        self.store.begin_run(self.run, self.req)
        self.store.write(self.req['files'][0]['path'], b'bad')
        self.source.download = Mock(return_value=b'xyz')
        run, second, _, _ = self.continue_run(self.run, self.req, 'b' * 26, self.req['files'])
        self.continue_run(run, second, 'c' * 26)
        self.assertEqual(self.store.load(f.manifest_path(ID))['files'][0]['status'], 'unavailable')
        self.assertEqual(self.store.load(f.manifest_path('b' * 26))['files'][0]['sha256'], f.digest(b'xyz'))

    def test_missing_receiver_reference_is_not_a_license_to_walk_old_pages(self):
        self.store.prepare(self.source, self.req)
        self.store.begin_run(self.run, self.req)
        self.req = dict(self.req, anchor_post_id='c' * 26, previous_index=f.index_path(self.run))
        self.store.prepare(self.source, self.req)
        current = self.store.read(f.BASE + '/current-run.json', 4096)
        path = Path(self.temp.name) / f.index_path(self.run)
        path.unlink()
        for data in (None, b'not JSON', f.encode(dict(schema=1, batches=[], previous=f.index_path(self.run)))):
            if data:
                self.store.write(f.index_path(self.run), data)
            with self.assertRaises((ValueError, OSError)):
                self.store.begin_run(str(uuid.uuid4()), self.req)
            self.assertEqual(current, self.store.read(f.BASE + '/current-run.json', 4096))

    def test_import_only_commits_complete_validated_stream(self):
        for data, size in ((b'pn', 3), (b'bad', 3), (b'pngextra', 3), (b'', 1 << 30)):
            with self.subTest(data=data, size=size), self.assertRaises(ValueError):
                self.store.import_input(io.BytesIO(self.payload(data, size)))
            self.assertFalse((Path(self.temp.name) / f.manifest_path(ID)).exists())
        with self.assertRaises(ValueError):
            self.store.import_input(io.BytesIO(b' ' * 65536 + b'\n'))
        self.store.import_input(io.BytesIO(self.payload()))
        self.assertEqual(self.store.load(f.manifest_path(ID))['files'][0]['status'], 'ready')

    def test_import_timeout_releases_lock(self):
        env = dict(os.environ, ORPHEUS_WORKSPACE_PATH=self.temp.name, MM_IMPORT_TIMEOUT='0.15')
        process = subprocess.Popen([sys.executable, '-I', f.__file__, 'import-input'],
                                   env=env, stdin=subprocess.PIPE, stderr=subprocess.PIPE)
        self.addCleanup(lambda: process.kill() if process.poll() is None else None)
        process.stdin.write(f.encode(self.req) + b'\n')
        process.stdin.flush()
        self.assertNotEqual(process.wait(timeout=5), 0)
        process.stdin.close()
        process.stderr.close()
        self.store.import_input(io.BytesIO(self.payload()))

    def test_sealed_output_retry_and_partial_upload(self):
        export = self.export()
        first = self.outbox('a.txt')
        self.outbox('sub/b.txt', b'def')
        self.source.fail_at = 2
        with self.assertRaises(OSError):
            self.store.export_output(self.source, export)
        self.store.write(first, b'changed')
        self.outbox('new.txt')
        output = self.store.export_output(self.source, export)
        self.assertEqual([x['sha256'] for x in output['files']], [f.digest(b'abc'), f.digest(b'def')])
        self.assertEqual(self.source.uploads, [('a.txt', b'abc'), ('b.txt', b'def'), ('b.txt', b'def')])
        self.store.export_output(self.source, export)
        self.assertEqual(len(self.source.uploads), 3)

    def test_damaged_snapshot_and_manifest(self):
        export = self.export()
        self.outbox()
        self.source.fail_at = 1
        with self.assertRaises(OSError):
            self.store.export_output(self.source, export)
        sealed = f'{f.BASE}/output/{self.run}/sealed/snapshot/report.txt'
        self.store.write(sealed, b'bad')
        with self.assertRaisesRegex(ValueError, 'damaged'):
            self.store.export_output(self.source, export)
        self.store.write(f'{f.BASE}/output/{self.run}/upload-manifest.json', b'{}')
        with self.assertRaises((KeyError, ValueError)):
            self.store.export_output(self.source, export)

    def test_process_crash_during_snapshot_never_commits_partial_files(self):
        export = self.export()
        first = self.outbox('a.txt', b'old')
        self.outbox('b.txt', b'second')
        program = '''
import json, os, sys
sys.path.insert(0, sys.argv[1])
import files
store = files.Store(sys.argv[2])
write = store.write
def crash(name, data):
    write(name, data)
    if '/snapshot/' in name:
        os._exit(23)
store.write = crash
store.seal(json.loads(sys.argv[3]))
'''
        result = subprocess.run([sys.executable, '-I', '-c', program,
                                 str(Path(__file__).resolve().parent), self.temp.name,
                                 json.dumps(export)], check=False)
        self.assertEqual(result.returncode, 23)
        base = Path(self.temp.name) / f'{f.BASE}/output/{self.run}'
        self.assertTrue(list(base.glob('.snapshot-*')))
        self.assertFalse((base / 'sealed').exists())
        self.assertFalse((base / 'upload-manifest.json').exists())
        self.store.write(first, b'new')
        result = self.store.export_output(self.source, export)
        self.assertEqual(result['stage'], 'ready')
        self.assertEqual(self.source.uploads, [('a.txt', b'new'), ('b.txt', b'second')])

    def test_output_limits_symlinks_and_empty(self):
        export = self.export()
        self.assertEqual(self.store.export_output(self.source, export)['files'], [])
        self.run = str(uuid.uuid4())
        export = self.export()
        path = self.outbox()
        os.symlink('/etc/passwd', Path(self.temp.name) / (path + '.link'))
        with self.assertRaises(ValueError):
            self.store.export_output(self.source, export)
        (Path(self.temp.name) / (path + '.link')).unlink()
        export['limits']['max_output_bytes'] = 1
        with self.assertRaises(ValueError):
            self.store.export_output(self.source, export)
        export['limits']['max_output_bytes'] = 100
        export['limits']['max_output_files'] = 1
        self.outbox('extra.txt')
        with self.assertRaises(ValueError):
            self.store.export_output(self.source, export)
        self.assertEqual(self.source.uploads, [])

    def test_http_hooks_round_trip_and_identity(self):
        source = self.source
        uploads = []
        class Handler(BaseHTTPRequestHandler):
            def log_message(self, *_args):
                pass

            def do_GET(self):
                self.assert_auth()
                routes = {'users/me': dict(id=ID), 'posts/' + ID: source.post(ID),
                          'posts/' + ID + '/files/info': source.files(ID)}
                key = self.path.removeprefix('/api/v4/')
                body = b'png' if key == 'files/' + FILE else f.encode(routes[key])
                self.send_response(200)
                self.end_headers()
                self.wfile.write(body)

            def assert_auth(self):
                if self.headers['Authorization'] != 'Bearer test-secret':
                    raise ValueError('missing authorization')

            def do_POST(self):
                self.assert_auth()
                raw = self.rfile.read(int(self.headers['Content-Length']))
                message = BytesParser(policy=default).parsebytes(
                    ('Content-Type: ' + self.headers['Content-Type'] + '\r\n\r\n').encode() + raw)
                parts = list(message.iter_parts())
                uploads.append((parts[0].get_payload(decode=True), parts[1].get_filename(), parts[1].get_payload(decode=True)))
                self.send_response(200)
                self.end_headers()
                self.wfile.write(f.encode(dict(file_infos=[dict(id=FILE, size=3)])))
        server = ThreadingHTTPServer(('127.0.0.1', 0), Handler)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        env = dict(os.environ, ORPHEUS_WORKSPACE_PATH=self.temp.name, MM_INPUT_MANIFEST=json.dumps(self.req),
                   MM_BASE_URL=f'http://127.0.0.1:{server.server_port}', MM_TOKEN_ENV='MM_TEST_TOKEN',
                   MM_TEST_TOKEN='test-secret', MM_EXPECTED_BOT_ID=ID, MM_SOURCE_ID='chat', MM_CHANNEL_ID=ID,
                   ORPHEUS_RUN_ID=self.run, ORPHEUS_SESSION_ID=str(uuid.uuid4()),
                   ORPHEUS_HOOK_OPERATION_ID=str(uuid.uuid4()))
        directory = Path(self.temp.name).parent / '.orpheus/hooks' / env['ORPHEUS_HOOK_OPERATION_ID']
        directory.mkdir(mode=0o700, parents=True)
        stop, confirmed = threading.Event(), set()

        def responder():
            while not stop.wait(0.005):
                try:
                    request = (directory / 'mm-read').read_bytes()
                except FileNotFoundError:
                    continue
                if request in confirmed:
                    continue
                confirmed.add(request)
                nonce = str(uuid.UUID(request.decode().split(':')[2]))
                tmp = directory / 'test-reply'
                tmp.write_bytes(request)
                tmp.replace(directory / ('mm-ok-' + nonce))

        peer = threading.Thread(target=responder)
        peer.start()
        self.addCleanup(peer.join)
        self.addCleanup(stop.set)
        def run(command):
            return subprocess.run([sys.executable, '-I', f.__file__, command], env=env, capture_output=True, timeout=5)
        prepared = run('prepare-input')
        self.assertEqual(prepared.returncode, 0, prepared.stderr)
        self.outbox('тест".txt')
        exported = run('export-output')
        self.assertEqual(exported.returncode, 0, exported.stderr)
        output = json.loads(exported.stdout)
        self.assertEqual(output['files'][0]['file_id'], FILE)
        self.assertEqual(uploads, [(ID.encode(), 'тест".txt', b'abc')])
        env['MM_EXPECTED_BOT_ID'] = 'c' * 26
        rejected = run('prepare-input')
        self.assertNotEqual(rejected.returncode, 0)
        self.assertNotIn(b'test-secret', rejected.stderr)
        self.assertEqual(len(confirmed), 5)


class ReadConfirmationTest(unittest.TestCase):
    def setUp(self):
        home = tempfile.TemporaryDirectory()
        self.addCleanup(home.cleanup)
        self.run, self.operation = str(uuid.uuid4()), str(uuid.uuid4())
        self.directory = Path(home.name) / '.orpheus/hooks' / self.operation
        self.directory.mkdir(mode=0o700, parents=True)
        self.request = self.directory / 'mm-read'
        env = patch.dict(os.environ, ORPHEUS_WORKSPACE_PATH=home.name + '/workspace',
                         ORPHEUS_RUN_ID=self.run, ORPHEUS_HOOK_OPERATION_ID=self.operation)
        env.start()
        self.addCleanup(env.stop)
        self.source = f.Mattermost('https://invalid.example', 'test-only', confirm_input=True)
        request = patch.object(f.http.client.HTTPSConnection, 'request', side_effect=ConnectionResetError())
        self.dispatch = request.start()
        self.addCleanup(request.stop)

    def reply(self, body=None):
        raw = self.request.read_bytes()
        run, operation, nonce = raw.decode().split(':')
        self.assertEqual((run, operation, uuid.UUID(nonce).version), (self.run, self.operation, 4))
        (self.directory / ('mm-ok-' + nonce)).write_bytes(raw if body is None else body)
        return raw

    def test_denies_missing_insecure_or_unbound_operation(self):
        for operation in ('', '../escape', str(uuid.uuid4()), self.operation):
            with self.subTest(operation=operation), patch.dict(os.environ, ORPHEUS_HOOK_OPERATION_ID=operation):
                self.directory.chmod(0o755)
                with self.assertRaises(RuntimeError):
                    self.source.download(FILE, 3)
        self.dispatch.assert_not_called()

    def test_stale_reply_and_wrong_operation_cannot_start_get(self):
        (self.directory / ('mm-ok-' + str(uuid.uuid4()))).write_bytes(b'old')
        with patch.object(f.time, 'sleep', side_effect=lambda _: self.reply(b'unrelated')):
            with self.assertRaises(RuntimeError):
                self.source.download(FILE, 3)
        self.assertFalse(self.request.exists())
        self.dispatch.assert_not_called()

    def test_expired_reply_and_absent_worker_stop_the_batch(self):
        for late in (False, True):
            with self.subTest(late=late), patch.object(f.time, 'monotonic', side_effect=[0, 0, 5]), \
                    patch.object(f.time, 'sleep', side_effect=lambda _: self.reply() if late else None):
                with self.assertRaises(RuntimeError):
                    f.read_input('file_download', self.source.download, FILE, 3)
                self.assertFalse(self.request.exists())
        self.dispatch.assert_not_called()

    def test_retry_cannot_reuse_first_confirmation(self):
        first = []

        def confirm(delay):
            if delay == 0.2:
                self.assertFalse(self.request.exists())
            elif not first:
                first.append(self.reply())
            else:
                self.assertNotEqual(first[0], self.reply(first[0]))

        with patch.object(f.time, 'sleep', side_effect=confirm):
            with self.assertRaises(RuntimeError):
                f.read_input('file_download', self.source.download, FILE, 3)
        self.dispatch.assert_called_once()


class AgentMemoryContext(unittest.TestCase):
    def test_common_client_and_private_run_context(self):
        import base64
        import hashlib
        import tempfile
        import os
        import runpy
        import uuid
        from pathlib import Path
        from unittest.mock import patch
        module = runpy.run_path(str(Path(__file__).with_name('files.py')))
        code = b'print("memory client fixture")\n'
        key = 'fixture-not-a-real-secret-' + 'x' * 20
        env = dict(AGENT_MEMORY_URL='https://memory.invalid/v1', AGENT_MEMORY_KEY=key,
                   AGENT_MEMORY_CLIENT_B64=base64.b64encode(code).decode(),
                   AGENT_MEMORY_CLIENT_SHA256=hashlib.sha256(code).hexdigest(),
                   ORPHEUS_SESSION_ID=str(uuid.uuid4()), ORPHEUS_RUN_ID=str(uuid.uuid4()))
        with tempfile.TemporaryDirectory() as root, patch.dict(os.environ, env):
            store = module['Store'](root)
            try:
                module['prepare_agent_memory'](store)
                path = Path(root) / '.agent-memory/current-run.json'
                self.assertNotIn(key, path.read_text())
                self.assertEqual(path.stat().st_mode & 0o777, 0o600)
                context = json.loads(path.read_text())
                self.assertEqual(context['session_id'], env['ORPHEUS_SESSION_ID'])
                self.assertEqual(context['run_id'], env['ORPHEUS_RUN_ID'])
                self.assertEqual((path.parent / 'memory.py').read_bytes(), code)
                with patch.dict(os.environ, {'AGENT_MEMORY_CLIENT_SHA256': '0' * 64}):
                    with self.assertRaises(Exception):
                        module['prepare_agent_memory'](store)
                self.assertEqual((path.parent / 'memory.py').read_bytes(), code)
            finally:
                store.close()


if __name__ == '__main__':
    unittest.main()
