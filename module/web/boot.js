import init from './pkg/zte_ui.js?v=e40f7c1cc207';
init(new URL('./pkg/zte_ui_bg.wasm?v=39158d31a0c5',import.meta.url)).catch(()=>{document.getElementById('app').textContent='界面加载失败，请刷新重试。';});
