package control

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jkfujr/opsd/internal/cluster"
	"github.com/jkfujr/opsd/internal/httpapi"
	"github.com/jkfujr/opsd/internal/webassets"
)

func TestStage2BrowserRecoveryUsesAuthenticatedList(t *testing.T) {
	if os.Getenv("OPSD_STAGE2_BROWSER") != "1" {
		t.Skip("设置 OPSD_STAGE2_BROWSER=1 运行控制台验收")
	}
	a := openThemeConsole(t, webassets.Assets(), webassets.Version())
	b := openThemeConsole(t, webassets.Assets(), webassets.Version())
	const key = "stage2-browser-receipt"
	sum := sha256.Sum256([]byte(a.node.ID + "\x00account:" + a.node.ID + ":1\x00" + key))
	id := a.node.ID + "_" + hex.EncodeToString(sum[:])
	if _, err := a.node.Submit(t.Context(), a.node.ID, cluster.Request{ID: id, Key: key, Kind: "name", Payload: json.RawMessage(`"原始操作"`)}); err != nil {
		t.Fatal(err)
	}
	var reads atomic.Int32
	now := time.Now().UTC()
	// 只替换登记 API 的数据。会话、页面构建和按 ID 读取走真实控制台。
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := a.server.authenticate(r); err == nil {
			switch r.URL.Path {
			case "/api/v2/request-registrations":
				write(w, 200, httpapi.RequestRegistrationList{Enabled: true, Items: []httpapi.PendingRegistration{{Key: key, Target: a.node.ID, Operation: "renameNode", CreatedAt: now.Add(-25 * time.Hour), ExpiresAt: now.Add(-time.Hour)}}})
				return
			case "/api/v2/requests/" + key:
				if reads.Add(1) == 1 {
					http.NotFound(w, r)
				} else {
					write(w, 200, httpapi.RequestReceipt{Key: key, Owner: a.node.ID, OperationId: &id, State: "accepted", CreatedAt: now})
				}
				return
			case "/api/v2/request-registrations/" + key:
				w.WriteHeader(204)
				return
			}
		}
		a.server.Handler().ServeHTTP(w, r)
	}))
	defer web.Close()
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	const script = `
import assert from 'node:assert/strict';
import { chromium } from 'playwright';
const [home, other, key, id] = process.argv.slice(1);
const browser = await chromium.launch(process.env.OPSD_STAGE2_BROWSER_CHANNEL ? {channel: process.env.OPSD_STAGE2_BROWSER_CHANNEL} : {});
try {
  async function login(base) {
    const ctx = await browser.newContext();
    const page = await ctx.newPage();
    await page.goto(base + '/signin');
    await page.getByLabel('账号', {exact:true}).fill('admin');
    await page.getByLabel('密码', {exact:true}).fill('test-password');
    await page.getByRole('button', {name:'登录',exact:true}).click();
    await page.getByRole('button', {name:/账号菜单/}).waitFor();
    return [ctx, page];
  }
  const [first] = await login(home);
  await first.close();
  const [fresh, page] = await login(home);
  await page.locator('.dock-pill').click();
  await page.getByText('凭证已过期 · 可查询', {exact:false}).waitFor();
  const local = await page.evaluate(() => JSON.stringify([localStorage, sessionStorage]));
  assert(!local.includes(key));
  const check = page.getByRole('button', {name:'核对原请求',exact:true});
  await check.click();
  await page.getByText('尚未查到原请求，请稍后核对').waitFor();
  const original = page.waitForResponse(r => r.url().endsWith('/api/v2/operations/' + id) && r.ok());
  await check.click();
  assert.equal((await (await original).json()).id, id);
  await check.waitFor({state:'hidden'});
  await fresh.close();
  const [spare, alternate] = await login(other);
  await alternate.goto(other + '/operations');
  await alternate.getByRole('heading', {name:'操作记录',exact:true}).waitFor();
  assert.equal(await alternate.getByRole('button', {name:'核对原请求'}).count(), 0);
  await spare.close();
  console.log('新浏览器重新登录、凭证过期、临时 404、同一操作 ID、另一独立会话隔离均通过');
} finally {
  await browser.close();
}
`
	cmd := exec.CommandContext(t.Context(), "node", "--input-type=module", "-e", script, web.URL, b.web.URL, key, id)
	cmd.Dir = root
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("浏览器待核对验收：%v\n%s", err, output)
	} else {
		t.Log(string(output))
	}
}
