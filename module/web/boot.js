import init from './pkg/m2a_ui.js?v=22bf53abd75d';
init(new URL('./pkg/m2a_ui_bg.wasm?v=a10c53687c57',import.meta.url)).catch(()=>{document.getElementById('app').textContent='界面加载失败，请刷新重试。';});
