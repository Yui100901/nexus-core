"""Offline regression for API environment, credentials, licenses, nodes and products.

From web/, run npm run build, then python tests/management.py.
Requires Python Playwright with Chromium (or pass --chromium PATH).
"""
import argparse
import asyncio
from pathlib import Path
from urllib.parse import parse_qs, urlsplit

from playwright.async_api import async_playwright, expect

DIST = Path(__file__).resolve().parents[1] / 'dist'
UI = 'http://localhost:5173'
BASE = 'http://localhost:8080'
OTHER = 'http://localhost:8081'


def button(page, name):
    return page.get_by_role('button', name=name, exact=True)


async def login(p, token='test-admin'):
    await p.get_by_label('管理员令牌').fill(token)
    await button(p, '登录').click()
    await expect(button(p, '退出管理')).to_be_visible()


async def mock_page(ctx, page, handler, control=True, identity=None):
    async def intercept(route):
        req = route.request
        url = urlsplit(req.url)
        if url.netloc == 'localhost:5173':
            if url.path in ('/licenses', '/nodes', '/access-lab', '/control', '/products'):
                return await route.fulfill(path=DIST / 'index.html')
            file = (DIST / url.path[1:]).resolve()
            if url.path.startswith('/assets/') and DIST in file.parents and file.is_file():
                return await route.fulfill(path=file)
            return await route.abort()
        headers = {'Access-Control-Allow-Origin': UI,
                   'Access-Control-Allow-Methods': 'GET, POST, PUT, PATCH, DELETE, OPTIONS',
                   'Access-Control-Allow-Headers': 'content-type, authorization, x-nexus-otp'}
        if req.method == 'OPTIONS':
            return await route.fulfill(status=204, headers=headers)
        if url.path == '/admin/session':
            expected = 'Bearer other-admin' if url.port == 8081 else 'Bearer test-admin'
            data = {'control_enabled': control, **(identity or {})} if req.headers.get('authorization') == expected else 403
        else:
            data = await handler(req, url)
        if data == 409:
            return await route.fulfill(status=409, json={
                'code': 409, 'message': 'node status does not allow this operation'}, headers=headers)
        if data in (401, 403):
            return await route.fulfill(status=data, json={'code': data}, headers=headers)
        await route.fulfill(json={'code': 200, 'data': data}, headers=headers)

    await ctx.route('**/*', intercept)
    p = await ctx.new_page()
    await p.goto(UI + page)
    return p


async def check_environment(ctx):
    calls = []
    waiting, release = asyncio.Event(), asyncio.Event()
    hold_a = False
    sent = []
    ctx.on('request', lambda req: sent.append((req.url, req.headers.get('authorization'))))

    async def handler(req, url):
        calls.append((url.port, req.method, url.path))
        if url.port == 8082:
            return []
        if hold_a and url.port == 8080:
            waiting.set()
            await release.wait()
        if url.path == '/health':
            return {'status': 'ok' if url.port == 8081 else 'A'}
        if url.path == '/licenses':
            return [{'id': 71, 'product_id': url.port, 'status': 1,
                     'license_key': 'test', 'license_key_hint': 'test',
                     'max_nodes': 2, 'max_concurrent': 1,
                     'validity_hours': 720}]
        return {}

    p = await mock_page(ctx, '/licenses', handler)
    detail = await ctx.new_page()
    confirm = await ctx.new_page()
    await asyncio.gather(detail.goto(p.url), confirm.goto(p.url))
    for tab in (p, detail, confirm):
        await login(tab)
        await expect(tab.locator('tbody')).to_contain_text('8080')
    await button(detail, '编辑').click()
    await button(confirm, '吊销').click()
    await expect(detail.locator('.modal-panel')).to_be_visible()
    await expect(button(confirm, '确认吊销')).to_be_visible()

    async def switch(base):
        await p.locator('#apiBase').fill(base)
        await p.get_by_title('保存 API 地址').click()

    await switch(BASE + '/')
    await expect(p.locator('#apiBase')).to_have_value(BASE)
    assert calls.count((8080, 'GET', '/licenses')) == 3
    hold_a = True
    await p.get_by_title('刷新 License 列表').click()
    await p.get_by_title('检测服务健康状态').click()
    await asyncio.wait_for(waiting.wait(), 5)
    await switch(OTHER)
    for tab in (p, detail, confirm):
        await expect(tab.locator('#apiBase')).to_have_value(OTHER)
        await expect(tab.get_by_label('管理员令牌')).to_be_visible()
        await expect(tab.locator('.modal-panel')).to_have_count(0)
        assert not await tab.evaluate('sessionStorage.getItem("nexus-core-admin-session")')
        await login(tab, 'other-admin')
        await expect(tab.locator('tbody')).to_contain_text('8081')
    release.set()
    await expect(p.locator('.health-pill')).to_have_text('ok')
    assert not [req for req in calls if req[1] != 'GET']
    await button(p, '吊销').click()
    async with p.expect_response(lambda r: r.url == OTHER + '/licenses/71/revoke'):
        await button(p, '确认吊销').click()
    assert [req for req in calls if req[1] != 'GET'] == [(8081, 'POST', '/licenses/71/revoke')]
    assert not any(url.startswith(OTHER) and auth == 'Bearer test-admin' for url, auth in sent)
    assert (OTHER + '/licenses/71/revoke', 'Bearer other-admin') in sent
    await switch('http://localhost:8082')
    await expect(p.locator('.health-pill.bad')).to_be_visible()
    await expect(button(p, '吊销')).to_have_count(0)


async def check_license_force_offline(ctx):
    rows = [{'id': i, 'product_id': 1, 'status': 1, 'current_node_count': 2,
             'max_nodes': 2, 'max_concurrent': 2, 'validity_hours': 48,
             'expired_at': '2027-01-30T12:00:00Z'} for i in (11, 22)]
    writes = []
    refreshed = asyncio.Event()

    async def handler(req, url):
        if url.path == '/licenses' and req.method == 'GET':
            if writes:
                refreshed.set()
            return rows
        if req.method != 'GET':
            writes.append((req.method, url.path, req.headers.get('authorization')))
        return {}

    p = await mock_page(ctx, '/licenses', handler, control=False)
    await login(p)
    target = p.locator('.license-list tbody tr').nth(1)
    dialog = p.get_by_role('dialog', name='强制下线此 License')
    await button(target, '强制下线').click()
    await expect(dialog).to_contain_text('License #22')
    await expect(dialog).to_contain_text('重新注册')
    await expect(dialog).to_contain_text('绑定和到期时间保持不变')
    await button(dialog, '取消').click()
    await expect(dialog).to_have_count(0)
    assert not writes
    await button(target, '强制下线').click()
    await button(dialog, '确认下线').click()
    await asyncio.wait_for(refreshed.wait(), 5)
    await expect(dialog).to_have_count(0)
    await expect(target).to_contain_text('已激活')
    await expect(target).to_contain_text('2 / 2')
    assert writes == [('POST', '/licenses/22/force-offline', 'Bearer test-admin')]


async def check_initial_features(ctx):
    rows = []
    issued = []

    async def handler(req, url):
        if url.path == '/health':
            return {'status': 'ok'}
        if req.method == 'GET' and url.path == '/licenses':
            return rows
        if req.method == 'POST' and url.path in ('/licenses', '/licenses/batch'):
            body = req.post_data_json
            issued.append((url.path, body.get('feature_mask')))
            result = []
            for _ in range(body.get('count', 1)):
                row = {**body, 'id': len(rows) + 1, 'status': 0, 'license_key_hint': '****hint'}
                rows.append(row)
                result.append({**row, 'license_key': 'issue-only-test-key'})
            return result if url.path.endswith('/batch') else result[0]
        return {}

    p = await mock_page(ctx, '/licenses', handler)
    await login(p)
    for submit, mask, count in [('创建', 'tier.pro', 1), ('批量创建', 'tier.basic', 2)]:
        await button(p, '新增授权').click()
        form = p.locator('form').filter(has=button(p, submit))
        field = form.get_by_label('功能掩码')
        if count > 1:
            await form.get_by_label('数量').fill(str(count))
        await field.fill('x' * 256)
        await button(form, submit).click()
        await expect(p.get_by_text('功能掩码最多 255 个字符').first).to_be_visible()
        await field.fill(mask)
        await button(form, submit).click()
        dialog = p.get_by_role('dialog')
        await expect(dialog.get_by_text('功能掩码 ' + mask, exact=True)).to_have_count(count)
        await button(dialog, '已保存，关闭').click()
        await expect(p.locator('tbody').get_by_text(mask, exact=True)).to_have_count(count)
        await expect(p.locator('body')).not_to_contain_text('issue-only-test-key')
    assert issued == [('/licenses', 'tier.pro'), ('/licenses/batch', 'tier.basic')]


async def check_license_patch(ctx):
    rows = [
        {'id': 7, 'product_id': 11, 'status': 1, 'license_key_hint': '****1234',
         'max_nodes': 3, 'current_node_count': 2, 'max_concurrent': 1, 'feature_mask': 'special',
         'validity_hours': 72, 'activated_at': '2026-01-07T08:12:00Z',
         'expired_at': '2026-01-12T14:34:56Z', 'remark': 'before'},
        {'id': 8, 'product_id': 11, 'status': 0, 'license_key_hint': '****5678',
         'max_nodes': 0, 'current_node_count': 0, 'max_concurrent': 0, 'feature_mask': '',
         'validity_hours': 72, 'activated_at': None, 'expired_at': None, 'remark': None},
    ]
    changes = []

    async def handler(req, url):
        if url.path == '/licenses':
            return rows
        if req.method == 'PATCH' and url.path == '/licenses/7':
            changes.append(req.post_data_json)
            rows[0].update(changes[-1])
            return 'updated'
        return {}

    p = await mock_page(ctx, '/licenses', handler)
    await login(p)
    headers = await p.locator('thead th').all_inner_texts()
    active, inactive = (p.locator('tbody tr').nth(i) for i in range(2))
    for title, key in [('激活时间', 'activated_at'), ('到期时间', 'expired_at')]:
        column = headers.index(title)
        stamp = await p.evaluate('v => new Date(v).toLocaleString()', rows[0][key])
        await expect(active.locator('td').nth(column)).to_have_text(stamp)
        await expect(inactive.locator('td').nth(column)).to_have_text('-')
    dialog = p.locator('form.modal-panel')
    for field, value in [('备注', 'only this note'), ('最大并发', '0')]:
        await button(active, '编辑').click()
        await dialog.get_by_label(field).fill(value)
        async with p.expect_response(lambda r: r.request.method == 'PATCH'):
            await button(dialog, '保存修改').click()
        await expect(dialog).to_have_count(0)
    assert changes == [{'remark': 'only this note'}, {'max_concurrent': 0}]
    await button(active, '编辑').click()
    limit = dialog.get_by_label('最大并发')
    notice = dialog.get_by_role('status')
    await limit.fill('1')
    await expect(notice).to_contain_text('保留本次最早上线的 1 台设备')
    await limit.fill('0')
    await expect(notice).to_have_count(0)
    await dialog.get_by_title('关闭', exact=True).click()
    assert len(changes) == 2


async def check_license_renewal(ctx):
    rows = [{'id': i, 'product_id': 11, 'status': 1, 'max_nodes': 2,
             'max_concurrent': 1, 'validity_hours': 48} for i in (7, 8)]
    calls, ledger = [], {}

    def commit(req, path):
        data = req.post_data_json
        license_id = int(path.split('/')[2])
        calls.append((license_id, data))
        key = (license_id, data['operation_id'])
        if key not in ledger:
            ledger[key] = data['extra_hours']
            rows[license_id - 7]['validity_hours'] += data['extra_hours']
        assert ledger[key] == data['extra_hours']

    async def handler(req, url):
        if url.path == '/licenses':
            return rows
        if req.method == 'POST' and url.path.endswith('/renew'):
            commit(req, url.path)
            return 'renewed'
        return {}

    p = await mock_page(ctx, '/licenses', handler)
    await login(p)
    dialog = p.locator('form.modal-panel')
    hours = dialog.get_by_label('续期小时')
    renew = button(dialog, '续期')
    edit = button(p.locator('.license-list'), '编辑')
    await edit.first.click()
    await hours.fill('12')
    await renew.dblclick(delay=35)
    await expect(hours).to_have_value('')
    await expect(renew).to_be_disabled()
    await expect(p.locator('.license-list tbody tr').first.locator('td').nth(7)).to_have_text('60')
    assert len(calls) == len(ledger) == 1
    assert calls[0][1]['operation_id']

    # Accept the second independent order, then drop its response.
    started, release = asyncio.Event(), asyncio.Event()

    async def lose_reply(route):
        if route.request.method != 'POST':
            return await route.fallback()
        commit(route.request, '/licenses/7/renew')
        started.set()
        await release.wait()
        await route.abort('connectionreset')

    await p.route(BASE + '/licenses/7/renew', lose_reply)
    await hours.fill('12')
    await hours.press('Enter')
    await asyncio.wait_for(started.wait(), 5)
    await expect(renew).to_be_disabled()
    await expect(hours).to_be_disabled()
    await renew.evaluate('el => el.click()')
    release.set()
    await expect(p.locator('.toast-card.error')).to_be_visible()
    assert len(calls) == len(ledger) == 2
    assert calls[0][1]['operation_id'] != calls[1][1]['operation_id']
    await p.unroute(BASE + '/licenses/7/renew', lose_reply)
    await p.reload()
    await edit.last.click()
    await hours.fill('12')
    await renew.click()
    await expect(hours).to_have_value('')
    await dialog.get_by_title('关闭').click()
    await edit.first.click()
    await hours.fill('12')
    await renew.click()
    await expect(hours).to_have_value('')
    assert len(calls) == 4 and len(ledger) == 3
    assert calls[1] == calls[3] and calls[2][1]['operation_id'] != calls[1][1]['operation_id']
    assert [row['validity_hours'] for row in rows] == [72, 60]

    await hours.fill('-12')
    await renew.click()
    await button(p.get_by_role('dialog'), '确认缩期').dblclick(delay=35)
    await expect(hours).to_have_value('')
    assert rows[0]['validity_hours'] == 60 and len(calls) == len(ledger) + 1 == 5


async def check_renewal_drafts(ctx):
    before, renewed, shortened = ('2099-01-01T00:00:00Z', '2099-01-02T00:00:00Z', '2099-01-01T12:00:00Z')
    rows = [{'id': i, 'product_id': 11, 'status': 1, 'max_nodes': 2, 'max_concurrent': 1,
             'validity_hours': 48, 'expired_at': before} for i in (7, 8)]
    writes = []

    async def handler(req, url):
        if url.path == '/licenses':
            return rows
        if req.method == 'POST' and url.path.endswith('/renew'):
            hours = req.post_data_json['extra_hours']
            writes.append((url.path, hours))
            rows[0]['validity_hours'] += hours
            rows[0]['expired_at'] = renewed if hours == 24 else shortened
            return 'renewed'
        return {}

    p = await mock_page(ctx, '/licenses', handler)
    await login(p)
    dialog = p.locator('form.modal-panel')
    hours = dialog.get_by_label('续期小时')
    renew = button(dialog, '续期')
    edit = button(p.locator('.license-list'), '编辑')
    for row in (edit.first, edit.first, edit.last):
        await row.click()
        await expect(hours).to_have_value('')
        await expect(renew).to_be_disabled()
        await hours.fill('-12')
        await dialog.get_by_title('关闭').click()

    # The preview must use the updated row even without reopening the editor.
    await edit.first.click()
    await hours.fill('24')
    await renew.click()
    await expect(hours).to_have_value('')
    await hours.fill('-12')
    await renew.click()
    confirm = p.get_by_role('dialog')
    await expect(confirm).to_contain_text('License #7 的有效期缩短 12 小时')
    for stamp in (renewed, shortened):
        local = await p.evaluate('v => new Date(v).toLocaleString()', stamp)
        await expect(confirm).to_contain_text(local)
    await button(confirm, '取消').click()
    await expect(confirm).to_have_count(0)
    assert writes == [('/licenses/7/renew', 24)]
    await hours.press('Enter')
    await button(confirm, '确认缩期').click()
    await expect(hours).to_have_value('')
    assert writes == [('/licenses/7/renew', 24), ('/licenses/7/renew', -12)]


async def check_license_archive(ctx):
    writes = []

    async def handler(req, url):
        if url.path == '/licenses':
            return []
        if url.path == '/license-cleanups/preview':
            body = req.post_data_json
            writes.append(body)
            return {**body, 'expired': 2, 'revoked': int(body['include_revoked']), 'deferred': 0,
                    'preview_id': str(len(writes)), 'expires_at': '2026-01-09T12:00:00Z'}
        if url.path == '/license-cleanups/invalid':
            writes.append((req.method, req.post_data_json))
            return {'processed': 2, 'skipped': 1, 'failed': 0}
        if url.path == '/license-cleanups/archived':
            return [{'id': 23, 'product_id': 7, 'license_key_hint': '****abcd', 'status': 2,
                     'archived_at': '2026-01-01T00:00:00Z'}]
        if url.path == '/license-cleanups/archived/23/renewals':
            return [{'operation_id': 'renew-23', 'extra_hours': 12}]
        if url.path == '/audit-logs' and parse_qs(url.query)['resource_id'] == ['23']:
            return [{'resource_id': 23, 'action': 'clean_invalid'}]
        return {}

    p = await mock_page(ctx, '/licenses', handler)
    await login(p)
    await button(p, '批量归档授权').click()
    await p.get_by_label('归档产品 ID').fill('7')
    await p.get_by_label('截止时间（本地）').fill('2026-01-02T08:00')
    await button(p, '预览归档').click()
    confirm = button(p, '确认归档本批')
    await expect(confirm).to_be_disabled()
    assert writes == [{'product_id': 7, 'cutoff': '2026-01-02T00:00:00.000Z',
                       'all_products': False, 'include_revoked': False}]
    await p.get_by_label('我确认归档后').check()
    await expect(confirm).to_be_enabled()
    await p.get_by_label('跨全部产品').check()
    await expect(confirm).to_have_count(0)
    await p.get_by_label('纳入已吊销授权').check()
    await button(p, '预览归档').click()
    await expect(p.get_by_text('本批已过期 2 条，已吊销 1 条', exact=False)).to_be_visible()
    await expect(confirm).to_be_disabled()
    await p.get_by_label('我确认归档后').check()
    await confirm.click()
    await expect(p.get_by_text('已归档 2 条，跳过 1 条，失败 0 条')).to_be_visible()
    assert writes[1:] == [{'cutoff': '2026-01-02T00:00:00.000Z', 'all_products': True, 'include_revoked': True},
                          ('DELETE', {'preview_id': '2', 'confirm': True})]
    await button(p, '历史授权').click()
    await expect(p.get_by_text('****abcd')).to_be_visible()
    await button(p, '续期记录').click()
    await expect(p.locator('.archive pre')).to_contain_text('renew-23')
    await button(p.locator('.archive'), '审计日志').click()
    await expect(p.locator('.archive pre')).to_contain_text('clean_invalid')


async def check_service_scope(ctx):
    writes = []
    scope = {'license_id': 7, 'product_id': 10, 'legacy': True,
             'mode': 'all', 'service_identifiers': []}
    services = [
        {'identifier': 'sync', 'name': '同步', 'product_id': None, 'status': 1},
        {'identifier': 'ping', 'name': '检测', 'product_id': 10, 'status': 1},
        {'identifier': 'old', 'name': '停用服务', 'product_id': 10, 'status': 2},
    ]

    async def handler(req, url):
        if url.path == '/licenses':
            return [{'id': 7, 'product_id': 10, 'status': 1, 'feature_mask': 'client-only'}]
        if url.path == '/licenses/7/service-scope':
            assert req.headers.get('authorization') == 'Bearer test-admin'
            if req.method == 'PUT':
                writes.append(req.post_data_json)
                if len(writes) == 1:
                    return 403
                scope.update(writes[-1], legacy=False)
            return {**scope, 'services': [
                {**item, 'allowed': item['status'] == 1 and (
                    scope['mode'] == 'all' or item['identifier'] in scope['service_identifiers'])}
                for item in services]}
        return {}

    p = await mock_page(ctx, '/licenses', handler)
    await login(p)
    await button(p, '远控范围').click()
    dialog = p.get_by_role('dialog')
    current = dialog.get_by_role('status')
    await expect(current).to_contain_text('当前允许全部 · 允许 2 项')
    await dialog.get_by_label('范围模式').select_option('allowlist')
    await expect(dialog.get_by_label('停用服务')).to_be_disabled()
    await dialog.get_by_label('同步').check()
    await button(dialog, '保存范围').click()
    await expect(dialog.get_by_role('alert')).to_be_visible()
    await expect(current).to_contain_text('当前允许全部')
    await button(dialog, '保存范围').click()
    await expect(current).to_contain_text('当前指定服务 · 允许 1 项')
    await button(dialog, '关闭窗口').click()
    await button(p, '远控范围').click()
    await expect(dialog.get_by_label('同步')).to_be_checked()
    await dialog.get_by_label('同步').uncheck()
    await expect(dialog).to_contain_text('保存后将禁止所有远控服务')
    await button(dialog, '保存范围').click()
    await expect(current).to_contain_text('当前全部禁止 · 允许 0 项')
    await dialog.get_by_label('范围模式').select_option('all')
    await button(dialog, '保存范围').click()
    await expect(current).to_contain_text('当前允许全部 · 允许 2 项')
    assert writes == [{'mode': 'allowlist', 'service_identifiers': ['sync']}] * 2 + [
        {'mode': 'none', 'service_identifiers': []}, {'mode': 'all', 'service_identifiers': []}]


async def check_release_plan(ctx):
    writes = []
    product = {'id': 10, 'name': 'Product A', 'status': 1, 'versions': []}

    async def handler(req, url):
        if url.path == '/health':
            return {'status': 'ok'}
        if url.path == '/products':
            return [product]
        body = req.post_data_json
        writes.append((url.path, body))
        if url.path == '/products/versions':
            version = {**body, 'id': len(product['versions']) + 1,
                       'status': 1 if body['release_method'] == 0 else 0}
            product['versions'].append(version)
            return version
        if url.path == '/products/versions/release':
            version = product['versions'][body['version_id'] - 1]
            version['release_date'] = body.get('release_date')
            version['status'] = 0 if version['release_date'] else 1
            return version['id']
        return {}

    p = await mock_page(ctx, '/products', handler)
    await login(p)
    modal = p.locator('form.modal-panel')
    method = modal.get_by_label('发布方式')
    when = modal.locator('input[type=datetime-local]')
    future = '2097-04-10T09:30'
    utc = '2097-04-10T01:30:00.000Z'

    async def start_version(code):
        await button(p, '新增版本').first.click()
        await modal.get_by_label('版本号').fill(code)
        await method.select_option('1')
        await expect(when).to_have_value('')
        await when.fill(future)

    async def save(code, mode):
        await button(modal, '创建版本').click()
        await expect(modal).to_have_count(0)
        expected = {'product_id': 10, 'version_code': code, 'description': None,
                    'release_method': mode}
        if mode == 1:
            expected['release_date'] = utc
        assert writes[-1] == ('/products/versions', expected)

    await start_version('1.0.0')
    await method.select_option('2')
    await expect(when).to_have_count(0)
    await method.select_option('1')
    await expect(when).to_have_value('')
    await button(modal, '创建版本').click()
    await expect(modal).to_be_visible()
    await when.fill('2000-01-01T00:00')
    await button(modal, '创建版本').click()
    await expect(p.get_by_text('请选择有效的未来发布时间')).to_be_visible()
    assert writes == []
    await when.fill(future)
    await method.select_option('2')
    await save('1.0.0', 2)
    await p.reload()
    await p.get_by_title('展开版本').click()
    pending = p.locator('.nested-table tr').filter(has_text='1.0.0')
    await expect(pending).to_contain_text('未发布')
    await expect(pending.locator('td').nth(3)).to_have_text('-')
    await button(pending, '定时').click()
    await expect(when).to_have_value('')
    await when.fill(future)
    await button(modal, '保存').click()
    await expect(modal).to_have_count(0)
    assert writes[-1] == ('/products/versions/release', {
        'product_id': 10, 'version_id': 1, 'release_date': utc,
    })
    await button(pending, '定时').click()
    await expect(when).to_have_value(future)
    await button(modal, '取消').click()
    await button(pending, '发布').click()
    await expect(button(pending, '发布')).to_be_disabled()
    assert writes[-1] == ('/products/versions/release', {'product_id': 10, 'version_id': 1})
    await start_version('1.1.0')
    await method.select_option('0')
    await save('1.1.0', 0)
    await start_version('1.2.0')
    await save('1.2.0', 1)
    assert len(writes) == 5


async def check_product_status(ctx):
    products = [{'id': 11, 'name': 'Product A', 'status': 1},
                {'id': 22, 'name': 'Product B', 'status': 1}]
    patches = []
    rejected = False

    async def handler(req, url):
        if url.path == '/health':
            return {'status': 'ok'}
        if req.method == 'PATCH':
            patches.append((url.path, req.post_data_json))
            if rejected:
                return 403
            products[0].update(req.post_data_json)
            return products[0]
        if url.path == '/products':
            status = parse_qs(url.query).get('status', [''])[0]
            return [item for item in products if not status or str(item['status']) == status]
        return {}

    p = await mock_page(ctx, '/products', handler)
    await login(p)
    modal = p.locator('form.modal-panel')
    row = p.locator('tbody tr').filter(has_text='Product A')
    other = p.locator('tbody tr').filter(has_text='Product B')
    status = modal.get_by_label('产品状态')
    confirm = p.get_by_role('dialog')

    async def select_status(before, after, message):
        await button(row, '编辑').click()
        await expect(status).to_have_value(str(before))
        await status.select_option(str(after))
        await expect(modal.get_by_role('status')).to_contain_text(message)
        await button(modal, '保存').click()
        await expect(confirm).to_contain_text('Product A')
        await expect(confirm).to_contain_text(message)

    async def filter_status(label):
        await p.locator('.filters select').select_option(label=label)
        async with p.expect_response(lambda r: r.url.startswith(BASE + '/products?')):
            await button(p, '筛选').click()

    await select_status(1, 2, '立即释放')
    await button(confirm, '取消').click()
    await expect(status).to_have_value('2')
    assert patches == []
    await button(modal, '保存').click()
    await button(confirm, '确认禁用').click()
    await expect(row).to_contain_text('禁用')
    await expect(other).to_contain_text('启用')
    await filter_status('禁用')
    await expect(other).to_have_count(0)
    await select_status(2, 1, '最低版本')
    await button(confirm, '确认启用').click()
    await expect(row).to_have_count(0)
    await filter_status('启用')
    await expect(row).to_contain_text('启用')

    await select_status(1, 3, '无过渡期')
    rejected = True
    async with p.expect_response(lambda r: r.status == 403):
        await button(confirm, '确认废弃').click()
    await expect(status).to_be_enabled()
    await expect(row).to_contain_text('启用')
    rejected = False
    await button(modal, '保存').click()
    await button(confirm, '确认废弃').click()
    await expect(row).to_have_count(0)
    await filter_status('废弃')
    await select_status(3, 1, '已吊销或过期')
    await button(confirm, '确认启用').click()
    await expect(row).to_have_count(0)
    await filter_status('全部')
    await expect(row).to_contain_text('启用')
    await expect(other).to_contain_text('启用')
    await button(row, '编辑').click()
    await modal.get_by_label('描述').fill('safe edit')
    await button(modal, '保存').click()
    await expect(row).to_contain_text('safe edit')
    assert patches == [('/products/11', {'status': value}) for value in (2, 1, 3, 3, 1)] + [
        ('/products/11', {'description': 'safe edit'}),
    ]


async def check_nodes(ctx):
    writes = []
    waiting, release = asyncio.Event(), asyncio.Event()
    load_started, allow_load = asyncio.Event(), asyncio.Event()
    first = True
    wrong_owner = False

    async def handler(req, url):
        nonlocal first
        if url.path == '/health':
            return {'status': 'ok'}
        if url.path == '/nodes':
            return [{'id': i, 'device_code': f'Device-{i}', 'status': 0} for i in (11, 22)]
        if url.path == '/node-capabilities':
            node = int(parse_qs(url.query).get('node_id', ['0'])[0])
            if not node:
                return []
            if node == 11 and first:
                first = False
                load_started.set()
                await allow_load.wait()
            if wrong_owner:
                node = 11
            # Intentionally reuse both the service identifier and the capability ID.
            return [{'id': 8, 'node_id': node, 'service_identifier': 'read',
                     'protocol': 'http', 'endpoint': f'endpoint-{node}', 'status': 1,
                     'schema': {'fields': {'target': {'default': node}}}}]
        if url.path == '/control-commands':
            cmd = req.post_data_json
            writes.append(cmd)
            if cmd['node_id'] == 11:
                waiting.set()
                await release.wait()
            return {**cmd, 'id': 21, 'status': 3, 'result': f"result-{cmd['node_id']}"}
        return {}

    p = await mock_page(ctx, '/nodes', handler)
    await login(p)
    card = p.locator('.service-card')

    async def edit(node):
        row = p.locator('tr').filter(has_text=f'Device-{node}')
        await button(row, '编辑').click()
        await expect(p.locator('.modal-head h2')).to_contain_text(f'#{node}')

    await edit(11)
    await asyncio.wait_for(load_started.wait(), 5)
    await p.get_by_title('关闭', exact=True).click()
    await edit(22)
    await expect(card).to_contain_text('endpoint-22')
    async with p.expect_response(lambda r: 'node_id=11' in r.url):
        allow_load.set()
    await p.wait_for_load_state('networkidle')
    await expect(card).to_contain_text('endpoint-22')
    await button(p, '调用服务').click()
    await expect(card).to_contain_text('result-22')
    assert writes == [{'node_id': 22, 'service_identifier': 'read', 'payload': {'target': 22}}]

    await p.get_by_title('关闭', exact=True).click()
    await edit(11)
    await expect(card).to_contain_text('endpoint-11')
    await button(p, '调用服务').click()
    await asyncio.wait_for(waiting.wait(), 5)
    await p.get_by_title('关闭', exact=True).click()
    await edit(22)
    await expect(card).to_contain_text('endpoint-22')
    async with p.expect_response(lambda r: r.url.endswith('/control-commands')):
        release.set()
    await p.wait_for_load_state('networkidle')
    await expect(card).not_to_contain_text('result-11')
    await expect(button(p, '刷新结果')).to_be_disabled()
    wrong_owner = True
    await p.get_by_title('刷新可用服务').click()
    await expect(p.get_by_text('服务与当前节点不匹配，请刷新可用服务')).to_be_visible()
    await expect(button(p, '调用服务')).to_have_count(0)
    assert len(writes) == 2


async def check_node_status(ctx):
    state = 0
    writes = []

    async def handler(req, url):
        nonlocal state
        if url.path == '/health':
            return {'status': 'ok'}
        if url.path == '/nodes':
            return [{'id': 11, 'device_code': 'Device-11', 'status': state}]
        if req.method == 'POST':
            action = url.path.split('/')[-1]
            writes.append(action)
            if action == 'restore-online' and state == 2:
                return 409
            if action == 'force-offline':
                assert req.post_data_json['reason'] == 'restart'
            state = {'unban': 0, 'ban': 2, 'force-offline': 3, 'restore-online': 0}[action]
        if req.method == 'DELETE':
            assert url.path == '/node-cleanups/unbound'
            return {'deleted': 0}
        return {}

    p = await mock_page(ctx, '/nodes', handler, control=False)
    await login(p)
    row = p.locator('tbody tr').filter(has_text='Device-11')
    modal = p.locator('form.modal-panel')
    actions = ('封禁', '强制下线', '恢复上线', '解封')

    async def check(container, *expected):
        for label in actions:
            if label in expected:
                await expect(button(container, label)).to_be_enabled()
            else:
                await expect(button(container, label)).to_have_count(0)

    await check(row, '封禁', '强制下线')
    await button(row, '编辑').click()
    await check(modal, '封禁', '强制下线')
    await modal.get_by_label('强制下线原因').fill('restart')
    await button(modal, '强制下线').click()
    await button(p, '确认下线').click()
    await check(modal, '封禁', '恢复上线')
    await check(row, '封禁', '恢复上线')

    # A different admin bans the node while this dialog still offers restore.
    state = 2
    await button(modal, '恢复上线').click()
    await expect(p.get_by_text('节点状态已变化，已刷新可用操作')).to_be_visible()
    await check(row, '解封')
    await check(modal, '解封')
    await expect(button(modal, '绑定')).to_be_disabled()
    await button(modal, '解封').click()
    await check(modal, '封禁', '强制下线')
    await check(row, '封禁', '强制下线')
    await expect(modal.get_by_label('强制下线原因')).to_have_value('')
    await button(modal, '清理无绑定节点').click()
    await expect(p.get_by_role('dialog')).to_contain_text('历史审计记录会保留')
    await button(p, '确认清理').click()
    await expect(p.get_by_text('已清理 0 个无绑定节点')).to_be_visible()
    await modal.get_by_title('关闭').click()
    await button(row, '删除').click()
    await expect(p.get_by_role('dialog')).to_contain_text('相同设备码可重新登记为新节点')
    await button(p.get_by_role('dialog'), '取消').click()
    await button(row, '封禁').click()
    await button(p, '确认封禁').click()
    await check(row, '解封')
    assert writes == ['force-offline', 'restore-online', 'unban', 'ban']


async def check_auth(ctx):
    calls = []
    expired = False

    async def handler(req, url):
        calls.append((url.path, req.headers.get('authorization')))
        if url.path == '/licenses':
            return [{'id': 11, 'product_id': 1, 'status': 1}]
        if url.path == '/health':
            return {'status': 'ok'}
        if url.path == '/nodes':
            if expired:
                return 401
            return [{'id': 11, 'device_code': 'Device-11', 'status': 0}]
        return []

    p = await mock_page(ctx, '/nodes', handler, control=False)
    token = p.get_by_label('管理员令牌')
    await expect(token).to_have_attribute('type', 'password')
    await token.fill('wrong-role')
    await button(p, '登录').click()
    await expect(p.get_by_role('alert')).to_be_visible()
    assert all(path == '/health' for path, _ in calls)
    await login(p)
    await expect(p.locator('tbody')).to_contain_text('Device-11')
    assert 'test-admin' not in await p.evaluate('JSON.stringify(localStorage)')
    await p.reload()
    await expect(p.locator('tbody')).to_contain_text('Device-11')
    await button(p, '编辑').click()
    await expect(p.locator('.modal-head h2')).to_contain_text('#11')
    await expect(p.get_by_title('刷新可用服务')).to_have_count(0)
    await p.get_by_title('关闭', exact=True).click()
    await p.goto(UI + '/licenses')
    await expect(button(p, '编辑')).to_be_visible()
    await expect(button(p, '远控范围')).to_have_count(0)
    await p.goto(UI + '/control')
    await expect(p.get_by_text('节点控制未启用')).to_be_visible()
    await p.goto(UI + '/nodes')
    await expect(p.locator('tbody')).to_contain_text('Device-11')
    expired = True
    await p.get_by_title('刷新节点列表').click()
    await expect(token).to_be_visible()
    await expect(button(p, '编辑')).to_have_count(0)
    assert not await p.evaluate('sessionStorage.getItem("nexus-core-admin-session")')
    expired = False
    await login(p)
    await button(p, '退出管理').click()
    await expect(token).to_be_visible()
    assert not await p.evaluate('sessionStorage.getItem("nexus-core-admin-session")')
    assert ('/nodes', 'Bearer test-admin') in calls
    assert set(calls) == {('/health', None), ('/nodes', 'Bearer test-admin'), ('/licenses', 'Bearer test-admin')}


async def check_device_credentials(ctx):
    calls = []
    strict = False

    async def handler(req, url):
        calls.append((req.method, url.path, req.headers.get('authorization')))
        if url.path == '/health':
            return {'status': 'ok'}
        if url.path == '/control-commands' and req.method == 'POST':
            return {'id': 42, 'receipt_pending': True, 'status': 1}
        if url.path == '/control-commands' and parse_qs(url.query).get('status') == ['6']:
            return [{'id': 43, 'node_id': 11, 'service_identifier': 'retired', 'status': 6}]
        if url.path == '/products/1/access-security':
            return {'enabled': strict, 'profile': {'product_id': 1, 'app_key': 'test',
                    'signing_key': 'verify', 'encryption_key': 'encrypt'}}
        if url.path == '/access/register':
            return {'node_id': 11, 'node_token': 'device-private', 'feature_mask': 'tier.pro'}
        if url.path == '/access/heartbeat':
            return {'online': True, 'feature_mask': ''}
        return []

    p = await mock_page(ctx, '/control', handler)
    await login(p)
    await button(p, '能力').click()
    await button(p, '上报能力').click()
    token = p.get_by_label('节点令牌')
    await token.fill('device-private')
    async with p.expect_response(lambda r: r.request.method == 'POST' and r.url == BASE + '/node-capabilities'):
        await button(p, '保存能力').click()
    await expect(token).to_have_value('')
    await button(p, '指令').click()
    await button(p, '下发指令').click()
    await button(p, '下发').click()
    await expect(p.get_by_role('alert')).to_contain_text('指令 #42 已派发，回执待确认')
    await button(p, '填写回执').click()
    await token.fill('device-private')
    async with p.expect_response(BASE + '/control-commands/42/complete'):
        await button(p, '提交回执').click()
    await expect(token).to_have_value('')
    await p.locator('.filters select').select_option(label='已失效')
    await button(p, '筛选').click()
    retired = p.locator('tbody tr').filter(has_text='retired')
    await expect(retired).to_contain_text('已失效')
    await expect(button(retired, '回执')).to_be_disabled()
    await p.goto(UI + '/access-lab')
    await expect(button(p, '退出管理')).to_be_visible()
    key = p.get_by_label('License Key')
    await expect(key).to_have_attribute('type', 'password')
    await key.fill('private-key')
    await button(p, '注册').click()
    await expect(button(p, '复制节点令牌')).to_be_visible()
    await expect(p.get_by_text('当前功能掩码 tier.pro')).to_be_visible()
    await expect(key).to_have_value('')
    await expect(p.locator('body')).not_to_contain_text('device-private')
    await button(p, '清除令牌').click()
    await expect(button(p, '复制节点令牌')).to_have_count(0)
    await key.fill('private-key')
    async with p.expect_response(BASE + '/access/heartbeat'):
        await button(p, '心跳').click()
    await expect(key).to_have_value('')
    await expect(p.get_by_text('当前功能掩码 无')).to_be_visible()
    strict = True
    await key.fill('private-key')
    await button(p, '注册').click()
    await expect(p.get_by_text('未发送 License Key。', exact=False)).to_be_visible()
    await expect(key).to_have_value('')
    assert 'device-private' not in await p.evaluate('JSON.stringify([localStorage, sessionStorage])')
    assert [(path, auth) for method, path, auth in calls if method == 'POST'] == [
        ('/node-capabilities', 'Bearer device-private'),
        ('/control-commands', 'Bearer test-admin'),
        ('/control-commands/42/complete', 'Bearer device-private'),
        ('/access/register', None), ('/access/heartbeat', None),
    ]
    assert all(auth == (None if path == '/health' else 'Bearer test-admin')
               for method, path, auth in calls if method == 'GET')
    strict = False
    await key.fill('private-key')
    await button(p, '注册').click()
    await expect(button(p, '复制节点令牌')).to_be_visible()
    await button(p, '退出管理').click()
    await expect(button(p, '复制节点令牌')).to_have_count(0)
    await p.goto(UI + '/products')
    await login(p)
    await p.get_by_role('link', name='接入调试').click()
    await key.fill('unsent-key')
    await button(p, '退出管理').click()
    await expect(key).to_have_value('')


async def check_credential_transport(ctx):
    sent = []
    ctx.on('request', lambda req: sent.append((req.url, req.headers.get('authorization'), req.post_data)))

    async def handler(req, url):
        if url.path == '/health':
            return {'status': 'ok'}
        return []

    p = await mock_page(ctx, '/access-lab', handler)
    await expect(p.get_by_role('alert')).to_contain_text('未登录时无法预查产品接入模式')
    await p.locator('#apiBase').fill('http://localhost.example.org:8080')
    await p.get_by_title('保存 API 地址').click()
    await expect(p.get_by_text('非本机 API 必须使用 HTTPS', exact=False)).to_be_visible()
    assert not await p.evaluate('localStorage.getItem("nexus-core-api-base")')

    async def restore(base):
        # Simulate a tab carrying a previously accepted API base and admin session.
        await p.evaluate("""base => {
            localStorage.setItem('nexus-core-api-base', base);
            sessionStorage.setItem('nexus-core-admin-session', JSON.stringify({base, token:'test-admin'}));
        }""", base)
        await p.goto(UI + '/nodes')
        await expect(p.locator('#apiBase')).to_have_value(base)

    for base in ('http://localhost.example.org:8080', 'http://127.0.0.1.example.org:8080',
                 'http://192.0.2.2:8080', 'http://[::2]:8080'):
        await restore(base)
        await expect(p.get_by_role('alert')).to_contain_text('管理台和 API 均须使用 HTTPS')
        await expect(p.get_by_label('管理员令牌')).to_have_count(0)
        assert not await p.evaluate('sessionStorage.getItem("nexus-core-admin-session")')
        await p.get_by_role('link', name='接入调试').click()
        await expect(p.get_by_label('License Key')).to_have_count(0)
        assert not [(url, auth) for url, auth, body in sent if url.startswith(base) and (auth or body)]

    for base in ('http://127.0.0.1:8080', 'http://[::1]:8080', 'https://service.example.org:8080'):
        await restore(base)
        await expect(button(p, '退出管理')).to_be_visible()
        assert (base + '/admin/session', 'Bearer test-admin', None) in sent


async def check_access_security(ctx):
    writes = []
    profile = {'product_id': 11, 'app_key': 'app-a', 'signing_key': 'verify-a', 'encryption_key': 'encrypt-a'}
    configured = False
    expired = False

    async def handler(req, url):
        nonlocal configured
        if url.path == '/health':
            return {'status': 'ok'}
        if req.headers.get('authorization') != 'Bearer test-admin':
            return 401
        if url.path == '/products':
            return [{'id': i, 'name': f'App-{i}', 'status': 1} for i in (11, 22)]
        if url.path == '/licenses':
            return [{'id': 33, 'product_id': 11, 'status': 1, 'max_nodes': 1, 'max_concurrent': 1}]
        if req.method == 'POST':
            writes.append((url.path, req.post_data_json))
        if url.path == '/products/22/access-security':
            # Do not display another product's configuration on an inconsistent reply.
            return {'enabled': True, 'profile': profile}
        if url.path == '/products/11/access-security':
            if req.method == 'POST':
                if configured:
                    profile.update(app_key='app-b', signing_key='verify-b', encryption_key='encrypt-b')
                configured = True
            if configured:
                return {'enabled': True, 'profile': {**profile, 'extra': 'omit-from-export'}}
            return {'enabled': False}
        if url.path == '/licenses/33/device-grants':
            return 401 if expired else {'grant': 'test-only-recovery', 'expires_at': '2099-01-01T00:00:00Z'}
        return {}

    p = await mock_page(ctx, '/products', handler, control=False)
    await p.clock.install()
    await p.evaluate("""Object.defineProperty(navigator, 'clipboard', {
        value: {writeText: async value => { window.copied = value; }}
    })""")
    await login(p)
    dialog = p.get_by_role('dialog')
    await button(p, '接入密钥').nth(1).click()
    await expect(dialog.get_by_role('alert')).to_be_visible()
    await expect(button(dialog, '复制接入配置')).to_have_count(0)
    await button(dialog, '关闭').click()
    await button(p, '接入密钥').first.click()
    await expect(dialog).to_contain_text('App-11')
    await button(dialog, '启用设备认证').click()
    await expect(dialog).to_contain_text('无法恢复兼容模式')
    await button(dialog, '取消').click()
    assert not writes
    for label in ('启用设备认证', '轮换应用密钥'):
        await button(dialog, label).click()
        await expect(dialog).to_contain_text('旧会话失效')
        await button(dialog, '确认' + label).click()
        await button(dialog, '复制接入配置').click()
        assert await p.evaluate('JSON.parse(window.copied)') == profile
        assert 'omit-from-export' not in await dialog.locator('textarea').input_value()
    assert writes == [('/products/11/access-security', {'action': action, 'confirm': True})
                      for action in ('enable', 'rotate')]
    await p.keyboard.press('Escape')
    await p.get_by_role('link', name='License').click()
    await button(p, '设备恢复码').click()
    await expect(dialog).to_contain_text('License #33')
    await expect(button(dialog, '签发恢复码')).to_be_disabled()
    await dialog.get_by_label('设备码').fill('case-SENSITIVE')
    await button(dialog, '签发恢复码').click()
    await expect(dialog).to_contain_text('case-SENSITIVE')
    await expect(dialog).to_contain_text('旧证书和会话立即失效')
    await button(dialog, '取消').click()
    assert len(writes) == 2
    await button(dialog, '签发恢复码').click()
    await button(dialog, '确认签发恢复码').click()
    await expect(dialog.get_by_label('一次性恢复码')).to_have_value('test-only-recovery')
    await button(dialog, '复制恢复码').click()
    assert await p.evaluate('window.copied') == 'test-only-recovery'
    grant = ('/licenses/33/device-grants', {'device_code': 'case-SENSITIVE', 'confirm': True})
    assert writes[2:] == [grant]
    assert 'test-only-recovery' not in await p.evaluate('JSON.stringify([localStorage, sessionStorage])')
    await p.clock.fast_forward(600001)
    await expect(dialog).to_have_count(0)
    expired = True
    await button(p, '设备恢复码').click()
    await expect(dialog.get_by_label('设备码')).to_have_value('')
    await dialog.get_by_label('设备码').fill('case-SENSITIVE')
    await button(dialog, '签发恢复码').click()
    await button(dialog, '确认签发恢复码').click()
    await expect(p.get_by_label('管理员令牌')).to_be_visible()
    await expect(dialog).to_have_count(0)
    assert writes[2:] == [grant, grant]


async def check_named_roles(ctx):
    writes = []
    identity = {'role': 'viewer', 'name': 'observer', 'otp_writes': False}

    async def handler(req, url):
        if req.method == 'GET':
            assert 'x-nexus-otp' not in req.headers
        if url.path == '/licenses':
            return [{'id': 5, 'product_id': 11, 'status': 1,
                     'max_nodes': 2, 'max_concurrent': 1, 'validity_hours': 24}]
        if url.path == '/licenses/5/renew':
            writes.append((req.method, req.headers.get('x-nexus-otp'), req.post_data_json))
            return 'renewed'
        return {}

    p = await mock_page(ctx, '/licenses', handler, control=False, identity=identity)
    await login(p)
    await expect(p.get_by_text('observer · 只读')).to_be_visible()
    await expect(p.locator('tbody')).to_contain_text('11')
    await expect(button(p, '新增授权')).to_have_count(0)
    await expect(button(p, '编辑')).to_have_count(0)
    await expect(button(p, '强制下线')).to_have_count(0)
    await expect(p.get_by_role('link', name='审计')).to_have_count(0)
    await button(p, '退出管理').click()
    identity.update(role='operator', name='alice', otp_writes=True)
    await login(p)
    await expect(p.get_by_text('alice · 运营')).to_be_visible()
    await expect(button(p, '吊销')).to_have_count(0)
    await button(p, '办理续期').click()
    await expect(button(p, '保存修改')).to_have_count(0)
    await p.get_by_label('续期小时').fill('3')
    await button(p, '续期').click()
    dialog = p.get_by_role('dialog', name='二次验证')
    await expect(dialog).to_contain_text('POST /licenses/5/renew')
    await dialog.get_by_label('动态验证码').fill('654321')
    await button(dialog, '取消').click()
    await expect(dialog).to_have_count(0)
    assert not writes
    await button(p, '续期').click()
    await expect(dialog.get_by_label('动态验证码')).to_have_value('')
    await dialog.get_by_label('动态验证码').fill('987654')
    await button(dialog, '验证并提交').click()
    await expect(p.get_by_label('续期小时')).to_have_value('')
    assert len(writes) == 1 and writes[0][:2] == ('POST', '987654')
    assert '987654' not in str(writes[0][2])
    saved = await p.evaluate('JSON.stringify([localStorage,sessionStorage])')
    assert '987654' not in saved and '654321' not in saved


async def main():
    parser = argparse.ArgumentParser()
    parser.add_argument('--chromium')
    args = parser.parse_args()
    async with async_playwright() as pw:
        browser = await pw.chromium.launch(executable_path=args.chromium)
        for test in (check_environment, check_initial_features, check_license_patch, check_license_renewal,
                     check_renewal_drafts, check_license_archive, check_license_force_offline,
                     check_nodes, check_node_status, check_auth, check_device_credentials,
                     check_release_plan, check_product_status, check_service_scope, check_access_security,
                     check_credential_transport, check_named_roles):
            ctx = await browser.new_context(offline=True, service_workers='block', timezone_id='Asia/Shanghai',
                                            viewport={'width': 1600, 'height': 1100})
            ctx.set_default_timeout(5000)
            try:
                await test(ctx)
                print(f'PASS {test.__name__}')
            finally:
                await ctx.close()
        await browser.close()


if __name__ == '__main__':
    asyncio.run(main())
