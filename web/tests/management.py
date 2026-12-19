"""Offline regression for API environment, credentials and node selection.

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


async def mock_page(ctx, page, handler, control=True):
    async def intercept(route):
        req = route.request
        url = urlsplit(req.url)
        if url.netloc == 'localhost:5173':
            if url.path in ('/licenses', '/nodes', '/access-lab', '/control'):
                return await route.fulfill(path=DIST / 'index.html')
            file = (DIST / url.path[1:]).resolve()
            if url.path.startswith('/assets/') and DIST in file.parents and file.is_file():
                return await route.fulfill(path=file)
            return await route.abort()
        headers = {'Access-Control-Allow-Origin': UI,
                   'Access-Control-Allow-Methods': 'GET, POST, PATCH, DELETE, OPTIONS',
                   'Access-Control-Allow-Headers': 'content-type, authorization'}
        if req.method == 'OPTIONS':
            return await route.fulfill(status=204, headers=headers)
        if url.path == '/admin/session':
            expected = 'Bearer other-admin' if url.port == 8081 else 'Bearer test-admin'
            data = {'control_enabled': control} if req.headers.get('authorization') == expected else 403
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
    assert set(calls) == {('/health', None), ('/nodes', 'Bearer test-admin')}


async def check_device_credentials(ctx):
    calls = []

    async def handler(req, url):
        calls.append((req.method, url.path, req.headers.get('authorization')))
        if url.path == '/health':
            return {'status': 'ok'}
        if url.path == '/access/register':
            return {'node_id': 11, 'node_token': 'device-private'}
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
    await token.fill('device-private')
    async with p.expect_response(BASE + '/control-commands/1/complete'):
        await button(p, '提交回执').click()
    await expect(token).to_have_value('')
    await p.goto(UI + '/access-lab')
    await expect(button(p, '退出管理')).to_be_visible()
    key = p.get_by_label('License Key')
    await expect(key).to_have_attribute('type', 'password')
    await key.fill('private-key')
    await button(p, '注册').click()
    await expect(button(p, '复制节点令牌')).to_be_visible()
    await expect(key).to_have_value('')
    await expect(p.locator('body')).not_to_contain_text('device-private')
    await button(p, '清除令牌').click()
    await expect(button(p, '复制节点令牌')).to_have_count(0)
    await key.fill('private-key')
    async with p.expect_response(BASE + '/access/heartbeat'):
        await button(p, '心跳').click()
    await expect(key).to_have_value('')
    assert 'device-private' not in await p.evaluate('JSON.stringify([localStorage, sessionStorage])')
    assert [(path, auth) for method, path, auth in calls if method == 'POST'] == [
        ('/node-capabilities', 'Bearer device-private'),
        ('/control-commands/1/complete', 'Bearer device-private'),
        ('/access/register', None), ('/access/heartbeat', None),
    ]
    assert all(auth == (None if path == '/health' else 'Bearer test-admin')
               for method, path, auth in calls if method == 'GET')


async def main():
    parser = argparse.ArgumentParser()
    parser.add_argument('--chromium')
    args = parser.parse_args()
    async with async_playwright() as pw:
        browser = await pw.chromium.launch(executable_path=args.chromium)
        for test in (check_environment, check_license_patch, check_nodes, check_node_status, check_auth, check_device_credentials):
            ctx = await browser.new_context(offline=True, service_workers='block',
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
