"""Offline regression for API environment and node selection.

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


async def mock_page(ctx, page, handler):
    async def intercept(route):
        req = route.request
        url = urlsplit(req.url)
        if url.netloc == 'localhost:5173':
            if url.path in ('/licenses', '/nodes'):
                return await route.fulfill(path=DIST / 'index.html')
            file = (DIST / url.path[1:]).resolve()
            if url.path.startswith('/assets/') and DIST in file.parents and file.is_file():
                return await route.fulfill(path=file)
            return await route.abort()
        headers = {'Access-Control-Allow-Origin': UI,
                   'Access-Control-Allow-Methods': 'GET, POST, OPTIONS',
                   'Access-Control-Allow-Headers': 'content-type, authorization'}
        if req.method == 'OPTIONS':
            return await route.fulfill(status=204, headers=headers)
        data = await handler(req, url)
        await route.fulfill(json={'code': 200, 'data': data}, headers=headers)

    await ctx.route('**/*', intercept)
    p = await ctx.new_page()
    await p.goto(UI + page)
    return p


async def check_environment(ctx):
    calls = []
    waiting, release = asyncio.Event(), asyncio.Event()
    hold_a = False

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
                     'license_key': 'test', 'max_nodes': 2, 'max_concurrent': 1,
                     'validity_hours': 720}]
        return {}

    p = await mock_page(ctx, '/licenses', handler)
    detail = await ctx.new_page()
    confirm = await ctx.new_page()
    await asyncio.gather(detail.goto(p.url), confirm.goto(p.url))
    for tab in (p, detail, confirm):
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
        await expect(tab.locator('tbody')).to_contain_text('8081')
        await expect(tab.locator('.modal-panel')).to_have_count(0)
    release.set()
    await expect(p.locator('.health-pill')).to_have_text('ok')
    assert not [req for req in calls if req[1] != 'GET']
    await button(p, '吊销').click()
    async with p.expect_response(lambda r: r.url == OTHER + '/licenses/71/revoke'):
        await button(p, '确认吊销').click()
    assert [req for req in calls if req[1] != 'GET'] == [(8081, 'POST', '/licenses/71/revoke')]
    await switch('http://localhost:8082')
    await expect(p.locator('.health-pill.bad')).to_be_visible()
    await expect(button(p, '吊销')).to_have_count(0)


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


async def main():
    parser = argparse.ArgumentParser()
    parser.add_argument('--chromium')
    args = parser.parse_args()
    async with async_playwright() as pw:
        browser = await pw.chromium.launch(executable_path=args.chromium)
        for test in (check_environment, check_nodes):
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
