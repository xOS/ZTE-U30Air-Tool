const el = (tag, cls = '', text = '') => {
  const node = document.createElement(tag);
  if (cls) node.className = 'zte-files-' + cls;
  node.textContent = text;
  return node;
};
const join = (dir, name) => dir ? dir + '/' + name : name;
const bytes = n => {
  const i = Math.min(4, Math.floor(Math.log2(Math.max(1, n)) / 10));
  return (n / 1024 ** i).toFixed(i ? 1 : 0) + ' ' + ['B','KiB','MiB','GiB','TiB'][i];
};
const types = {dir:'文件夹', image:'图片', video:'视频', audio:'音频', text:'文本', other:'其他'};
function kind(row) {
  if (row.dir) return 'dir';
  const name = row.name.toLowerCase();
  if (/\.(png|jpe?g|webp|gif|avif)$/.test(name)) return 'image';
  if (/\.(mp4|m4v|webm|mov)$/.test(name)) return 'video';
  if (/\.(mp3|m4a|flac|wav|ogg)$/.test(name)) return 'audio';
  if (/\.(txt|md|csv|tsv|log|conf|ini|json|xml|yaml|yml|properties|css|js|html|sh|srt|toml)$/.test(name)) return 'text';
  return 'other';
}
const icons = {
  image:'M3 4h18v16H3z M3 17l6-7 4 5 3-3 5 6 M16 8h1',
  video:'M3 5h18v14H3z M10 9l5 3-5 3z',
  audio:'M9 18V6l11-2v12 M9 18a3 3 0 1 1-3-3h3 M20 16a3 3 0 1 1-3-3h3',
  text:'M5 3h14v18H5z M9 8h6 M9 12h6 M9 16h4',
  other:'M5 3h9l5 5v13H5z M14 3v6h5'
};
function icon(type) {
  const i = el('span','icon');
  i.dataset.kind = type;
  if (type==='dir') {
    i.innerHTML = '<svg viewBox="0 0 28 24" fill="none" aria-hidden="true">' +
      '<path fill="currentColor" d="M1 5a3 3 0 0 1 3-3h6a3 3 0 0 1 2.1.88L14.2 5H23a3 3 0 0 1 3 3v10H1z"/>' +
      '<rect x="4" y="7" width="19" height="9" rx="1.6" fill="white" opacity=".94"/>' +
      '<path fill="var(--admin-blue)" d="M3.2 9h21.6a2.2 2.2 0 0 1 2.19 2.5l-1.05 7.88A3 3 0 0 1 23 22H5a3 3 0 0 1-2.94-2.62L1.01 11.5A2.2 2.2 0 0 1 3.2 9Z"/>' +
      '<path d="M17.5 17.5H22" stroke="white" stroke-linecap="round" stroke-width="1.8"/></svg>';
    return i;
  }
  i.innerHTML = '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.7" stroke-linejoin="round" stroke-linecap="round" aria-hidden="true"><path d="' + icons[type] + '"/></svg>';
  return i;
}
function select(label, options) {
  const input = el('select');
  input.setAttribute('aria-label',label);
  for (const [key,text] of Object.entries(options)) input.add(new Option(text,key));
  return input;
}
const chunkSize = 512 * 1024;
const crcTable = Uint32Array.from({length:256}, (_,i) => {
  for (let j=0; j<8; j++) i = i & 1 ? (i >>> 1) ^ 0xedb88320 : i >>> 1;
  return i;
});
async function checkPrefix(file, count, expected) {
  let crc = -1;
  for (let i=0; i<count; i+=chunkSize) {
    const data = new Uint8Array(await file.slice(i, Math.min(i+chunkSize,count)).arrayBuffer());
    for (const value of data) crc = crcTable[(crc ^ value) & 255] ^ (crc >>> 8);
  }
  return ((crc ^ -1) >>> 0) === expected;
}
function encodeChunk(blob) {
  return new Promise((resolve,reject) => {
    const reader = new FileReader();
    reader.onerror = () => reject(new Error('无法读取本地文件'));
    reader.onload = () => resolve(reader.result.split(',')[1]);
    reader.readAsDataURL(blob);
  });
}

export function zteFileManager({settings,post,actionButton,confirmAction,registerRefresh,block,glyph,themedSelect,syncPickers,usageLevel}) {
  const wrap = el('div','workspace'), tabs = el('div'), share = el('div','settings');
  tabs.className='segmented zte-service-tabs';
  tabs.setAttribute('role','group');
  tabs.setAttribute('aria-label','文件共享');
  share.append(...settings);
  const files = block('共享文件','zte-files'), storage = block('存储信息','zte-files-storage');
  const body = files.querySelector('.advanced-content'), capacity = storage.querySelector('.advanced-content');
  const status = el('output','status');
  status.setAttribute('aria-live','polite');
  const panels = [files,share,storage];
  wrap.append(tabs,status,...panels);
  const button = (text,fn,cls) => {
    const b = actionButton(text);
    if (cls) b.className = 'zte-files-' + cls;
    b.addEventListener('click',() => { void fn(); });
    return b;
  };
  const root = select('共享目录',{}), filter = select('类型',{'':'所有类型',...types});
  const sort = select('排序',{name:'名称排序',modified:'最新修改',size:'最大优先'});
  function picker(input) {
    const label=input.getAttribute('aria-label');
    const field=themedSelect(input,label);
    field.querySelector('.select-trigger').setAttribute('aria-label',label);
    return field;
  }
  const search = el('input');
  search.type = 'search';
  search.placeholder = '搜索当前目录';
  search.setAttribute('aria-label',search.placeholder);
  const pick = el('input');
  pick.type = 'file';
  pick.multiple = pick.hidden = true;
  const crumbs = el('div','crumbs'), actions = el('div','bar'), filters = el('div','filters');
  const transfer = el('div','transfer'), batch = el('div','bar'), list = el('div','list');
  const usage=el('small','available'), partials=el('div','parts');
  const locationBar = el('div','bar'), controls = el('fieldset','controls');
  let dir = '', bin = false, rows = [], clip, busy = false, grid = false, limit = 80;
  const selected = new Set();
  const request = async (action, fields = {}) => (await post('zte-files',
    {root:root.value, action, ...fields}, 600000)).json();
  function report(text='',error=false) {
    status.textContent = text;
    status.dataset.error = String(error);
  }
  async function run(fn) {
    if (busy) return;
    controls.disabled = busy = true;
    report();
    try { await fn(); }
    catch (e) { report(e.message || '操作失败，请刷新核对',true); }
    finally { controls.disabled = busy = false; }
  }
  const tabButtons = ['文件管理','共享设置','存储信息'].map((name,index) => {
    const tab = button(name,() => {
      if (busy) return;
      panels.forEach((p,i) => {
        p.hidden = index !== i;
        tabButtons[i].setAttribute('aria-pressed',String(i===index));
      });
      report();
      if (index===2) void run(() => volumes(false));
    });
    tab.className='segment';
    panels[index].id=['zte-files-browser','zte-files-sharing','zte-files-storage'][index];
    tab.setAttribute('aria-controls',panels[index].id);
    tab.setAttribute('aria-pressed',String(index===0));
    tabs.append(tab);
    panels[index].hidden = index !== 0;
    return tab;
  });

  async function volumes(update) {
    const {items} = await request('volumes');
    capacity.replaceChildren();
    for (const item of items) {
      const pct = item.total > 0 ? (item.total-item.free)/item.total*100 : null;
      const row = el('div','usage'), meter = el('progress');
      meter.max=100;
      meter.hidden=!Number.isFinite(pct);
      meter.value=meter.hidden ? 0 : pct;
      meter.dataset.bar='storage';
      meter.dataset.usageLevel=usageLevel(pct);
      meter.setAttribute('aria-label',item.label+' 存储占用');
      row.append(el('strong','',item.label),el('span','',meter.hidden ? '—' : Math.round(pct)+'% 已用'),meter,
        el('small','', '可用 '+bytes(item.free)+' / 共 '+bytes(item.total)+' · 预留 '+bytes(item.reserve)+' · 可写 '+bytes(item.usable)));
      capacity.append(row);
    }
    capacity.append(el('p','note','多个共享目录可能位于同一存储卷，容量无需相加。移入回收站的文件仍占用空间。'));
    if (update) {
      const last = root.value;
      root.replaceChildren(...items.map(i => new Option(i.label,i.id)));
      if (items.some(i => i.id===last)) root.value=last;
      else { dir=''; bin=false; clip=null; }
      root.disabled=!items.length;
      syncPickers.get(root)();
    }
    if (!items.length) throw new Error('没有可用的共享目录，请检查存储挂载');
  }

  function popup(title,wide=false) {
    const box = el('dialog','dialog'), foot = el('div','bar');
    box.classList.toggle('zte-files-wide',wide);
    box.setAttribute('aria-label',title);
    box.append(el('h2','',title),foot);
    foot.append(button('关闭',() => box.close()));
    wrap.append(box);
    box.addEventListener('close',() => box.remove(),{once:true});
    return {box,foot};
  }
  function ask(title,initial='') {
    return new Promise(resolve => {
      const {box,foot} = popup(title);
      const input = el('input');
      input.value=initial;
      input.maxLength=255;
      input.setAttribute('aria-label',title);
      input.placeholder='请输入名称';
      const ok = button('确定',() => {
        if (!input.value.trim() || /[\\/:]/.test(input.value) || ['.','..'].includes(input.value)) {
          input.setCustomValidity('请输入有效的文件或文件夹名称');
          input.reportValidity();
          return;
        }
        box.close('ok');
      });
      input.oninput=() => input.setCustomValidity('');
      input.onkeydown=e => { if (e.key==='Enter' && !e.isComposing) ok.click(); };
      foot.append(ok);
      foot.before(input);
      box.addEventListener('close',() => resolve(box.returnValue==='ok' ? input.value : null),{once:true});
      box.showModal();
      input.select();
    });
  }
  function url(items,preview=false) {
    const q = new URLSearchParams({root:root.value});
    for (const row of items) q.append('path',join(dir,row.name));
    if (items.length>1 || items[0].dir) q.set('zip','1');
    if (preview) q.set('preview','1');
    return '/v1/zte-files/content?'+q;
  }
  function download(items) {
    const a=el('a');
    a.href=url(items);
    if (a.href.length>7000 || items.length>100) {
      report('所选项目过多，请分批下载或直接下载整个文件夹',true);
      return;
    }
    a.download=items.length>1 || items[0].dir ? 'ZTE-files.zip' : items[0].name;
    if (window.zteExportPort) window.zteExportPort.postMessage(JSON.stringify([a.download,null,a.href]));
    else a.click();
    report('已请求下载 '+a.download);
  }

  async function preview(row,asText=false) {
    if (row.dir) return navigate(join(dir,row.name));
    const type = asText ? 'text' : kind(row), path = join(dir,row.name);
    const data = type==='text' ? await request('read',{path}) : null;
    const {box,foot} = popup(row.name,true);
    foot.append(button('下载',() => download([row])));
    if (data) {
      const editor=el('textarea'), note=el('p','note');
      editor.value=data.text;
      editor.setAttribute('aria-label','文本内容');
      editor.spellcheck=false;
      const save=button('保存修改',async () => {
        save.disabled=true;
        try {
          const crlf=data.text.includes('\r\n');
          const text=crlf ? editor.value.replaceAll('\n','\r\n') : editor.value;
          await request('save',{path,revision:data.revision,text});
          box.close();
          await run(load);
          report('已保存 '+row.name);
        } catch (e) { note.textContent=e.message; }
        finally { save.disabled=false; }
      });
      foot.before(editor,note);
      foot.append(save);
    } else if (['image','video','audio'].includes(type)) {
      const media = el(type==='image'?'img':type);
      media.controls=true;
      media.alt=row.name;
      media.src=url([row],true);
      media.onerror=() => { if (box.open) foot.before(el('p','note','当前设备无法预览此文件，可下载后打开。')); };
      box.addEventListener('close',() => { media.removeAttribute('src'); media.load?.(); });
      foot.before(media);
    } else {
      foot.before(el('p','note',bytes(row.size)+' · 此格式可下载后查看'));
      if (row.size<=chunkSize) foot.append(button('按文本打开',() => { box.close(); void run(() => preview(row,true)); }));
    }
    box.showModal();
  }
  async function load() {
    selected.clear();
    limit=80;
    rows=[];
    render();
    list.textContent='正在读取文件…';
    partials.replaceChildren();
    usage.textContent='';
    try {
      const data=await request(bin?'bin':'list',{path:dir});
      rows=data.items;
      for (const part of data.parts||[]) {
        const row=el('div','bar');
        const summary=bytes(part.size)+' · '+new Date(part.modified).toLocaleString('zh-CN');
        row.append(el('small','','未完成的上传 · '+summary),button('清理片段',() => run(async () => {
          if (!await confirmAction('永久清理此上传片段？清理后需要重新上传。',[['大小与时间',summary]])) return;
          await request('discard',{path:dir,id:part.name,revision:part.revision,confirmed:true});
          await load();
          report('已清理上传片段');
        })));
        partials.append(row);
      }
      const item=data.space;
      usage.textContent=item ? '可写 '+bytes(item.usable)+' · 已预留 '+bytes(item.reserve) : '暂时无法核实可用空间';
    }
    finally { render(); }
  }
  async function navigate(next='',trash=false) {
    dir=next;
    bin=trash;
    search.value=filter.value='';
    syncPickers.get(filter)();
    await load();
  }
  function refresh() {
    return run(async () => { await volumes(true); await load(); });
  }
  async function newFolder() {
    const name=await ask('新建文件夹');
    if (name) { await request('mkdir',{path:join(dir,name)}); await load(); report('已新建 '+name); }
  }
  async function rename(row) {
    const name=await ask('重命名',row.name);
    if (name && name!==row.name) {
      await request('move',{path:join(dir,row.name),revision:row.revision,target:join(dir,name)});
      await load();
      report('已重命名为 '+name);
    }
  }
  async function apply(items,action) {
    const verb={delete:'移入回收站',purge:'永久删除',restore:'恢复',move:'移动',copy:'复制'}[action];
    if (['delete','purge'].includes(action) && !await confirmAction(
      action==='delete'?'将所选项目移入回收站？':'永久删除所选项目？此操作无法撤销。',
      [['项目',items.length===1 ? items[0].name : items.length+' 项'],['目录',root.selectedOptions[0].text+(dir?'/'+dir:'')]])) return;
    let done=0, skipped=0;
    try {
      for (const row of items) {
        const fields={id:row.id,confirmed:true,path:join(dir,row.name),revision:row.revision};
        if (action==='move'||action==='copy') {
          fields.path=join(clip.dir,row.name);
          fields.target=join(dir,row.name);
          if (rows.some(item => item.name===row.name)) {
            const name=await ask('同名项目已存在，另存为或关闭跳过',row.name);
            if (!name || name===row.name) { skipped++; continue; }
            fields.target=join(dir,name);
          }
        }
        report('正在'+verb+' '+row.name);
        await request(action,fields);
        done++;
      }
      report('已'+verb+' '+done+' 项'+(skipped?'，跳过 '+skipped+' 项':''));
    } catch (e) { throw new Error('已完成 '+done+' 项，'+e.message); }
    finally {
      if (action==='move'||action==='copy') clip=null;
      await load();
    }
  }

  async function uploads(files) {
    let done=0, skipped=0, paused=false, cancel=false;
    const meter=el('progress'), note=el('span');
    const stop=button('暂停',() => { paused=true; });
    const discard=button('取消上传',() => { cancel=true; });
    transfer.replaceChildren(note,meter,stop,discard);
    try {
      const jobs=[], names=new Set(rows.map(item=>item.name));
      note.textContent='正在核算所选文件的空间…';
      for (const file of files) {
        if (cancel || paused || !wrap.isConnected) return;
        let name=file.name;
        while (name && names.has(name)) {
          name=await ask('同名项目已存在，另存为或关闭跳过',name);
          if (name && names.has(name)) name=null;
        }
        if (!name) { skipped++; continue; }
        names.add(name);
        const path=join(dir,name);
        const key='zte-upload:'+JSON.stringify([root.value,path,file.size,file.lastModified]);
        let id=localStorage.getItem(key);
        if (!id) {
          id=Array.from(crypto.getRandomValues(new Uint8Array(16)),v=>v.toString(16).padStart(2,'0')).join('');
        }
        const meta={path,id,size:String(file.size)};
        note.textContent='正在检查 '+name;
        let {offset,crc}=await request('resume',meta);
        if (offset && (offset>file.size || !(await checkPrefix(file,offset,crc)))) {
          if (!await confirmAction('本地文件与上次上传内容不一致。丢弃未完成的片段并重新上传？')) return;
          await request('cancel',meta);
          offset=0;
        }
        jobs.push({file,name,meta,key,offset});
      }
      if (!jobs.length) { report('已跳过所有文件'); return; }
      const plan=await request('plan',{files:jobs.map(job=>({size:job.meta.size,offset:String(job.offset)}))});
      usage.textContent='本批预计写入 '+bytes(plan.need)+' · 可写 '+bytes(plan.usable);
      for (const job of jobs) {
        const {file,name,meta,key}=job;
        let offset=job.offset;
        localStorage.setItem(key,meta.id);
        meter.max=file.size||1;
        do {
          meter.value=offset;
          note.textContent=(done+skipped+1)+' / '+files.length+' · '+name+' · '+Math.floor(offset/meter.max*100)+'%';
          if (cancel) {
            if (offset) await request('cancel',meta);
            localStorage.removeItem(key);
            report('已取消后续上传');
            return;
          }
          if (paused || !wrap.isConnected) {
            report('上传已暂停，重新选择同一文件即可续传');
            return;
          }
          const data=await encodeChunk(file.slice(offset,offset+chunkSize));
          const result=await request('upload',{...meta,offset:String(offset),data});
          offset=result.offset;
        } while (offset<file.size);
        localStorage.removeItem(key);
        done++;
      }
      report('已上传 '+done+' 个文件'+(skipped?'，跳过 '+skipped+' 个':''));
    } catch (e) { throw new Error(e.message+(e.status===507?'。请先释放空间或减少所选文件。':'。重新选择同一文件可尝试续传')); }
    finally { transfer.replaceChildren(); if (wrap.isConnected) await load(); }
  }

  const view=button('网格',() => { grid=!grid; render(); });
  const recycle=button('回收站',() => run(() => navigate('',!bin)));
  const reload=button('刷新',refresh);
  reload.dataset.actionTone='blue';
  reload.insertAdjacentHTML('afterbegin',glyph('refresh'));
  const upload=button('上传文件',() => pick.click());
  upload.className='button primary';
  const folder=button('新建文件夹',() => run(newFolder));
  locationBar.append(picker(root),reload,recycle);
  actions.append(upload,folder,view,pick);
  filters.append(search,picker(filter),picker(sort));
  controls.append(locationBar,usage,crumbs,actions,filters,batch,list,partials);
  body.append(transfer,controls,el('p','note','控制台可独立访问共享目录。SMB 关闭后仍可使用，删除的文件可在当前共享目录的回收站恢复。'));
  pick.onchange=() => {
    const files=Array.from(pick.files);
    pick.value='';
    if (files.length) void run(() => uploads(files));
  };
  root.onchange=() => { clip=null; void run(() => navigate()); };
  search.oninput=filter.onchange=sort.onchange=() => { selected.clear(); limit=80; render(); };
  function render() {
    if (recycle.dataset.actionTone !== (bin?'blue':'orange')) {
      recycle.dataset.actionTone=bin?'blue':'orange';
      recycle.textContent=bin?'返回文件':'回收站';
      recycle.insertAdjacentHTML('afterbegin',glyph(bin?'zte-back':'queue-clear'));
    }
    upload.hidden=folder.hidden=bin;
    view.textContent=grid?'列表':'网格';
    crumbs.replaceChildren(button('根目录',() => run(() => navigate()),'link'));
    if (bin) crumbs.append(el('span','','/ 回收站'));
    if (dir) {
      let next='';
      for (const part of dir.split('/')) {
        const target=join(next,part);
        crumbs.append(el('span','','/'),button(part,() => run(() => navigate(target)),'link'));
        next=target;
      }
    }
    list.classList.toggle('zte-files-grid',grid);
    const query=search.value.toLowerCase();
    const visible=rows.filter(row => (!filter.value || kind(row)===filter.value) && row.name.toLowerCase().includes(query));
    visible.sort((a,b) => Number(b.dir)-Number(a.dir) ||
      (sort.value!=='name' && b[sort.value]-a[sort.value]) || a.name.localeCompare(b.name,'zh-CN',{numeric:true}));
    list.replaceChildren();
    const updateBatch=() => {
      batch.replaceChildren();
      const items=Array.from(selected);
      const all=items.length===visible.length && items.length>0;
      batch.append(button(all?'取消全选':'全选',() => {
        selected.clear();
        if (!all) visible.forEach(row=>selected.add(row));
        render();
      },'link'),el('span','count',items.length?'已选 '+items.length+' 项':visible.length+' 项'));
      if (items.length) {
        if (!bin) {
          batch.append(button('下载',() => download(items)));
          if (items.length===1) batch.append(button('重命名',() => run(() => rename(items[0]))));
          for (const action of ['copy','move']) {
            batch.append(button(action==='copy'?'复制':'移动',() => {
              clip={dir,items,action};
              selected.clear();
              render();
            }));
          }
        } else batch.append(button('恢复',() => run(() => apply(items,'restore'))));
        batch.append(button(bin?'永久删除':'删除',() => run(() => apply(items,bin?'purge':'delete'))));
      } else if (clip && !bin) {
        const verb=clip.action==='copy'?'复制':'移动';
        batch.append(el('span','count','已选 '+clip.items.length+' 项，请进入目标目录'),
          button(verb+'到这里',() => run(() => apply(clip.items,clip.action))),
          button('取消',() => { clip=null; render(); }));
      }
    };
    updateBatch();
    for (const row of visible.slice(0,limit)) {
      const item=el('div','row'), check=el('input'), title=el('span','name',row.name);
      check.type='checkbox';
      check.setAttribute('aria-label','选择 '+row.name);
      check.checked=selected.has(row);
      item.dataset.selected=String(check.checked);
      check.onchange=() => {
        if (check.checked) selected.add(row); else selected.delete(row);
        item.dataset.selected=String(check.checked);
        updateBatch();
      };
      const open=button('',() => bin ? check.click() : run(() => preview(row)),'open');
      const info=el('span','info');
      const date=new Date(row.modified).toLocaleString('zh-CN',{year:'numeric',month:'2-digit',day:'2-digit',hour:'2-digit',minute:'2-digit'});
      info.append(title,el('small','',[(row.dir?'文件夹':bytes(row.size)),date,row.original].filter(Boolean).join(' · ')));
      open.append(icon(kind(row)),info);
      item.append(check,open);
      list.append(item);
    }
    if (!visible.length) list.append(el('p','empty',rows.length?'未找到匹配的项目':bin?'回收站为空':'此目录为空'));
    if (visible.length>limit) list.append(button('加载更多',() => { limit+=80; render(); }));
  }
  const read=registerRefresh(files,refresh);
  registerRefresh(storage,() => run(() => volumes(false)));
  void read();
  return wrap;
}

