import init from './pkg/m2a_ui.js?v=b3d1957b80f2';
init(new URL('./pkg/m2a_ui_bg.wasm?v=a10c53687c57',import.meta.url)).catch(()=>{document.getElementById('app').textContent='界面加载失败，请刷新重试。';});
