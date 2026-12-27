// Exercise the browser's label observer without a device or third-party DOM.
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import vm from 'node:vm';

const script = readFileSync(new URL('../internal/app/assets/web/labels.js', import.meta.url), 'utf8');
class Element {
  querySelectorAll() { return []; }
  matches() { return false; }
  closest(selector) { return selector === '.page-footer' ? this : null; }
}

for (const format of ['APK', 'Magisk 模块']) {
  const app = new Element();
  const footer = {nodeType: 3, parentElement: app, data: 'ZTE-U30Air-Tool v1.2.3'};
  let notify;
  const document = {
    documentElement: {dataset: {}},
    getElementById: () => app,
    createTreeWalker: () => ({nextNode: () => null}),
  };
  const env = {
    zteRelease: '3.2.2', zteInstallFormat: format, zteFirmware: false,
    document, Element, Node: {TEXT_NODE: 3}, NodeFilter: {SHOW_TEXT: 4},
    MutationObserver: class {
      constructor(fn) { notify = fn; }
      observe() {}
    }
  };
  vm.runInNewContext(script, env);
  assert.equal(document.documentElement.dataset.zteInstallFormat === 'APK', format === 'APK');
  notify([{type: 'childList', addedNodes: [footer]}]);
  for (let i = 0; i < 5; i++) notify([{type: 'characterData', target: footer}]);
  assert.equal(footer.data, 'ZTE-U30Air-Tool v3.2.2 · ' + format);
  const hint = vm.runInNewContext("translate('输入原后台的管理员密码')", env);
  assert.equal(hint, format === 'APK' ? '输入面板密码，未设置时使用原厂密码' : '输入原后台的管理员密码');
}
console.log('Verified APK and Magisk footer updates and login hints.');
