const projectName = 'ZTE-U30Air-Tool';
const headerTitle = 'ZTE-U30 Air';
const replacements = [
  ['粘贴钉钉机器人的完整 Webhook 地址', 'https://api.day.app/你的设备密钥'],
  ['地址只保存在设备中，保存后不回显。', '粘贴 Bark App 中复制的完整地址，包含服务器和设备密钥。'],
  ['机器人使用关键词校验时，请在钉钉中添加相同关键词。', '通知前缀会显示在每条 Bark 通知的标题。'],
  ['SEC 开头；未启用加签可留空', '填写 Bark 设备密钥'],
  ['清除已保存的加签密钥', '清除已保存的 Bark 设备密钥'],
  ['加签密钥（选填）', 'Bark 设备密钥'],
  ['机器人 Webhook', 'Bark 地址'],
  ['消息前缀 / 安全关键词', '通知标题前缀'],
  ['如何配置机器人', '如何配置 Bark'],
  ['测试消息已送达钉钉群。', 'Bark 已确认测试推送。'],
  ['天玑900m2a', projectName], ['M2A-77', projectName],
  ['Tailnet  配置', 'Tailscale'], ['Tailnet ', 'Tailscale'],
  ['钉钉机器人', 'Bark'], ['钉钉', 'Bark'], ['Webhook', '服务器地址'],
  ['每日额度（MB）', '每日额度（MiB）'], ['每月额度（MB）', '每月额度（MiB）'],
  ['下载 MTK 日志', '采集日志'],
];
const actionLabels = new Map([
  ['保存 Wi-Fi 设置', '保存设置'],
  ['重启 Wi-Fi 热点', '重启热点'],
  ['关闭 Wi-Fi 热点', '关闭热点'],
  ['添加到名单', '加入名单'],
  ['保存访问控制', '保存规则'],
  ['使用此配置', '启用配置'],
  ['恢复默认频段', '默认频段'],
  ['扫描运营商', '扫描网络'],
  ['清零流量统计', '流量清零'],
  ['读取联系人', '读联系人'],
  ['发送测试消息', '测试推送'],
  ['清空待转发任务', '清空队列'],
  ['恢复出厂设置', '恢复出厂'],
  ['下载配置备份', '下载备份'],
  ['检查系统更新', '检查更新'],
  ['上传并恢复配置', '恢复配置'],
  ['上传并升级固件', '升级固件'],
  ['下载系统日志', '下载日志'],
  ['保存并应用', '保存应用'],
  ['保存完整配置', '保存配置'],
  ['保存设备访问名单', '保存名单'],
  ['删除此过滤规则', '删除规则'],
  ['删除此配置', '删除配置'],
  ['发送此短信', '发送短信'],
  ['应用所选频段', '应用频段'],
  ['应用小区锁定', '应用锁定'],
  ['应用无线设置', '应用设置'],
  ['保存信号或休眠设置', '保存设置'],
  ['保存设备设置', '保存设置'],
]);
const titleLabels = new Map([
  ['连接与网络制式', '网络接入'],
  ['频段、信道与带宽', '无线参数'],
  ['广播与隔离', '热点访问'],
  ['信号与休眠', '热点节能'],
  ['局域网与 DHCP', '局域网配置'],
  ['屏幕与设备', '屏幕设置'],
  ['重启与恢复', '设备重启'],
  ['流量统计与限额', '流量限额'],
  ['备份、还原与升级', '系统维护'],
  ['网络与流量概览', '网络概览'],
  ['网络模式与 SIM', '移动网络'],
  ['在线设备与地址', '在线设备'],
  ['无线与 USB 调试', 'ADB 调试'],
  ['局域网与系统', '设备设置'],
  ['新建与发送', '发送短信'],
]);
function translate(s) {
  s = s.replace(/\bKT-[A-Z0-9]+-Tool\b/g, projectName).replace(/\bKT-[A-Z0-9]+ 随身WiFi/g, headerTitle);
  for (const [before, after] of replacements) s = s.replaceAll(before, after);
  return s;
}
const app = document.getElementById('app');
const release = typeof zteRelease === 'string' ? zteRelease : '';

if (zteFirmware) {
  document.documentElement.dataset.deviceFirmware = 'zte-u30air';
  const updateButtons = new Set(['检查系统更新', '上传并升级固件', '升级固件']);
  const hide = element => element.style.setProperty('display', 'none', 'important');
  const hideFirmwareControls = () => {
    for (const field of app.querySelectorAll('#firmware-file')) hide(field.closest('label') || field);
    for (const button of app.querySelectorAll('#log-firmware-upload, .advanced-actions button')) {
      if (button.id === 'log-firmware-upload' || updateButtons.has(button.textContent.trim())) hide(button);
    }
  };
  if (app) {
    hideFirmwareControls();
    new MutationObserver(hideFirmwareControls).observe(app, {childList: true, subtree: true});
  }
}

function sidebarFooter(footer) {
  if (footer.textContent !== projectName) footer.textContent = projectName;
}

function translateText(node) {
  if (!node.parentElement) return;
  const sidebar = node.parentElement.closest('.sidebar footer');
  if (sidebar) {
    sidebarFooter(sidebar);
    return;
  }
  const actionLabel = actionLabels.get(node.data.trim());
  const action = actionLabel && node.parentElement.closest('button:not(.select-trigger, .choice-option), a.button');
  const title = titleLabels.get(node.data.trim());
  const heading = title && node.parentElement.closest('h1,h2,h3,h4,h5,h6,summary,legend,[role="heading"]');
  let text = translate(action ? actionLabel : heading ? title : node.data);
  if (text.trim() === projectName && node.parentElement.matches('.topbar .brand > span:not(.brand-mark)')) {
    text = text.replace(projectName, headerTitle);
  }
  if (release && node.parentElement.closest('.page-footer')) {
    text = text.replace(/v[0-9]+[.][0-9]+[.][0-9]+/, 'v' + release);
  }
  if (text !== node.data) node.data = text;
}

function decorate(node) {
  if (node.parentElement?.closest('#zte-device-monitor')) return;
  if (node.nodeType === Node.TEXT_NODE) {
    translateText(node);
    return;
  }
  if (!(node instanceof Element)) return;
  const footer = node.closest('.sidebar footer');
  if (footer) {
    sidebarFooter(footer);
    return;
  }
  for (const item of node.querySelectorAll('.sidebar footer')) sidebarFooter(item);
  const fields = '[placeholder], a[href*="dingtalk"], #device';
  const elements = node.matches(fields) ? [node, ...node.querySelectorAll(fields)] : node.querySelectorAll(fields);
  for (const element of elements) {
    if (element.hasAttribute('placeholder')) {
      const translated = translate(element.placeholder);
      if (translated !== element.placeholder) element.placeholder = translated;
    }
    if (element.matches('a[href*="dingtalk"]')) element.href = 'https://github.com/Finb/Bark/blob/master/docs/tutorial.md';
    if (element.id === 'device' && element.value === 'M2A-77') element.value = 'U30 Air';
  }
  const nodes = document.createTreeWalker(node, NodeFilter.SHOW_TEXT);
  for (let text = nodes.nextNode(); text; text = nodes.nextNode()) translateText(text);
}

document.title = projectName;
new MutationObserver(changes => {
  for (const change of changes) {
    if (change.type === 'characterData') decorate(change.target);
    else for (const node of change.addedNodes) decorate(node);
  }
}).observe(app, {childList: true, subtree: true, characterData: true});
decorate(app);
