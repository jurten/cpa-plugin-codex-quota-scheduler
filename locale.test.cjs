const { test } = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const vm = require('node:vm');
const html = fs.readFileSync(__dirname + '/management_page.html', 'utf8');
const script = html.split('<script>')[1].split('</script>')[0].replace('{{json .}}', '{}');
const locales = script.slice(script.indexOf('const LOCALE_STORAGE_KEY'), script.indexOf('function watchParentLocale'));
test('scheduler locale follows saved choice, host, then browser', () => {
  new vm.Script(script);
  function detect(saved, parent, language) {
    const window = {localStorage: {getItem: () => saved}, document: {documentElement: {lang: 'en'}}};
    window.parent = parent ? {document: {documentElement: {lang: parent}}} : window;
    return vm.runInNewContext(locales + '\ndetectLocale()', {window, navigator: {language}});
  }
  assert.equal(detect('en', 'zh-CN', 'zh'), 'en');
  assert.equal(detect('zh-CN', 'en', 'en'), 'zh-CN');
  assert.equal(detect(null, 'en', 'zh'), 'en');
  assert.equal(detect('invalid', null, 'zh-TW'), 'zh-CN');
  assert.equal(detect(null, null, 'es-AR'), 'en');
});
