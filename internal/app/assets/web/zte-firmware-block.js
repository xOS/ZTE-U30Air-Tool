{
  const appRoot = document.getElementById('app');
  document.documentElement.dataset.deviceFirmware = 'zte-u30air';
  const updateButtons = new Set(['检查系统更新', '上传并升级固件', '升级固件']);
  const hide = element => element.style.setProperty('display', 'none', 'important');
  const hideFirmwareControls = () => {
    for (const field of appRoot.querySelectorAll('#firmware-file')) hide(field.closest('label') || field);
    for (const button of appRoot.querySelectorAll('#log-firmware-upload, .advanced-actions button')) {
      if (button.id === 'log-firmware-upload' || updateButtons.has(button.textContent.trim())) hide(button);
    }
  };
  if (appRoot) {
    hideFirmwareControls();
    new MutationObserver(hideFirmwareControls).observe(appRoot, { childList: true, subtree: true });
  }
}
