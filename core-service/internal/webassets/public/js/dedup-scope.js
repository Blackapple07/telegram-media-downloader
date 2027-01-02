import { api } from './api.js';
import { t } from './i18n.js';
import { confirmSheet } from './sheet.js';
import { escapeHtml as esc, showToast } from './utils.js';

const $ = id => document.getElementById('dup-' + id);
// Keep the controls understandable if a previous locale bundle is cached.
const fallbackLabels = {
    all: '全部群组',
    search: '搜索群组名称或 ID，可多选',
    mode: '去重范围',
    type: '文件类型',
    group: '群组内去重',
    topic: '话题内去重',
    global: '跨群组去重',
    allTypes: '全部类型',
    photo: '图片',
    video: '视频',
    audio: '音频',
    document: '文件',
    groupHelp: '同一个文件出现在多个群组时，每个群组各保留一份。',
    topicHelp: '同一个文件出现在多个话题时，每个话题各保留一份。没有话题的文件按群组比较。',
    globalHelp: '把所选群组放在一起比较。批量删除后，同一个文件可能只在一个群组中保留。',
    tools: '校验和重新索引只按群组筛选，包含群内所有文件类型和话题。',
    external: '对比外部文件夹',
    help: '按所选群组和类型对比本地媒体库。读取两边文件核验 SHA-256，名称可以不同。只移动勾选的外部副本，保留媒体库文件。',
    path: '服务器上的外部文件夹绝对路径',
    compare: '开始对比',
    checking: '正在核对文件内容，请保持页面打开…',
    same: '内容相同',
    only: '未找到副本',
    different: '同名但内容不同',
    error: '无法核验',
    move: '移到隔离文件夹',
    moved: '已隔离',
    skipped: '未通过复核的文件留在原处。',
    confirm: '将再次核对两边的内容，把相同的外部文件移到原目录下的隐藏文件夹 .tgdl-duplicates-…，保留原有子目录。可从中移回，不会释放磁盘空间。',
    select: '全选或取消所有相同副本',
    more: '显示更多',
    none: '当前范围内没有已确认的重复文件。可点击扫描检查未计算哈希的文件。',
    keep: '每组至少要保留一个可用文件，请检查选择和磁盘连接。',
};
function label(key) {
    return t('dedup.scope.' + key, fallbackLabels[key]);
}
const selected = new Set();
let generation = 0;

export async function maintenanceUrl(action) {
    const query = new URLSearchParams();
    if (selected.size) query.set('selected', '1');
    for (const id of selected) query.append('groupId', id);
    const verify = action === 'files/verify';
    const title = $(verify ? 'verify-btn' : 'reindex-btn').textContent.trim();
    const names = $('chosen').textContent + (selected.size ? ' (' + [...selected].join(', ') + ')' : '');
    const note = verify ? t('dedup.scope.verifyNote') : t('dedup.scope.indexNote');
    const ok = await confirmSheet({
        title,
        message: [names, label('tools'), note].join('\n'),
        confirmLabel: title,
        danger: verify,
    });
    return ok ? '/api/maintenance/' + action + '?' + query : null;
}

export function scopedUrl(action) {
    const query = new URLSearchParams({ scope: $('scope').value, kind: $('kind').value });
    for (const id of selected) query.append('groupId', id);
    return '/api/maintenance/dedup/' + action + '?' + query;
}

function options(values) {
    return values.map(v => `<option value="${v}">${esc(label(v || 'allTypes'))}</option>`).join('');
}

export function initScope(refresh) {
    const group = new URLSearchParams(location.hash.split('?')[1]).get('groupId');
    selected.clear();
    if (group) selected.add(group);
    const token = ++generation;
    const field = 'tg-input w-full text-sm';
    $('filters').inert = false;
    $('filters').innerHTML = `
      <section class="bg-tg-panel rounded-xl p-4 mb-3 space-y-3">
        <div class="flex flex-wrap gap-3">
          <details class="flex-1 min-w-0" style="flex-basis:230px">
            <summary class="cursor-pointer text-sm font-medium text-tg-blue"><i class="ri-group-line"></i> <span id="dup-chosen"></span> ▾</summary>
            <input class="${field} mt-2" type="search" id="dup-search" placeholder="${esc(label('search'))}" aria-label="${esc(label('search'))}">
            <button type="button" class="text-xs text-tg-blue py-2" id="dup-reset">${esc(label('all'))}</button>
            <div class="max-h-48 overflow-y-auto" id="dup-groups"></div>
          </details>
          <label class="text-xs text-tg-textSecondary">${esc(label('mode'))}
            <select class="${field}" id="dup-scope">${options(['group','topic','global'])}</select>
          </label>
          <label class="text-xs text-tg-textSecondary">${esc(label('type'))}
            <select class="${field}" id="dup-kind">${options(['','photo','video','audio','document'])}</select>
          </label>
        </div>
        <p class="text-xs text-tg-textSecondary" id="dup-info"></p>
        <details class="border-t border-tg-border/30 pt-3">
          <summary class="cursor-pointer text-sm font-medium"><i class="ri-folder-shared-line"></i> ${esc(label('external'))}</summary>
          <p class="text-xs text-tg-textSecondary my-2">${esc(label('help'))}</p>
          <div class="flex gap-2 flex-wrap">
            <input class="${field} flex-1 min-w-0" id="dup-source" placeholder="${esc(label('path'))}" aria-label="${esc(label('path'))}">
            <button class="tg-btn-secondary text-sm px-3" id="dup-compare" type="button">${esc(label('compare'))}</button>
          </div>
          <div id="dup-report" class="text-sm mt-2" aria-live="polite"></div>
        </details>
      </section>`;
    let groups = [];
    let version = 0;
    const reset = () => {
        version++;
        $('report').replaceChildren();
        $('compare').disabled = false;
    };
    function summary() {
        const names = [...selected].map(id => groups.find(g => g.id === id)?.name || id);
        $('chosen').textContent = names.length ? names.join(' · ') : label('all');
        $('info').textContent = label($('scope').value + 'Help') + ' ' + label('tools');
    }
    function changed() {
        reset();
        summary();
        refresh();
    }
    function list() {
        const q = $('search').value.trim().toLowerCase();
        $('groups').innerHTML = groups.filter(g => (g.name+' '+g.id).toLowerCase().includes(q))
            .map(g => `<label class="flex items-center gap-2 text-sm py-1 cursor-pointer"><input type="checkbox" value="${esc(g.id)}" ${selected.has(g.id)?'checked':''}><span class="truncate">${esc(g.name)}</span><small class="text-tg-textSecondary">${esc(g.id)}</small></label>`).join('');
    }
    $('groups').onchange = e => {
        const input = e.target;
        if (input.checked) selected.add(input.value);
        else selected.delete(input.value);
        changed();
    };
    $('reset').onclick = () => { selected.clear(); list(); changed(); };
    $('search').oninput = list;
    $('scope').onchange = $('kind').onchange = changed;
    $('source').oninput = reset;
    summary();
    api.get('/api/maintenance/dedup/groups').then(r => {
        if (token !== generation) return;
        groups = r.groups;
        list();
        summary();
    }).catch(e => showToast(e.message,'error'));

    async function compare(picks) {
        const folder = $('source').value.trim();
        if (!folder) return $('source').focus();
        const url = scopedUrl('external');
        const current = ++version;
        const stale = () => token !== generation || current !== version;
        const report = $('report');
        const button = $('compare');
        button.disabled = true;
        const filters = $('filters');
        if (picks) filters.inert = true;
        report.textContent = label('checking');
        try {
            const r = await api.post(url, {folder,picks}, {timeoutMs:3600000});
            if (stale()) return;
            if (picks) {
                const moved = r.files.filter(f => f.state==='moved').length;
                report.textContent = label('moved') + ' ' + moved + ' / ' + Object.keys(picks).length +
                    (r.batch ? ' · ' + folder + '/' + r.batch : '') + ' ' + label('skipped');
                return;
            }
            const counts = ['same','only','different','error'].map(k =>
                label(k)+' '+r.files.filter(f => f.state===k).length);
            report.innerHTML = `<p class="mb-2">${esc(counts.join(' · '))}</p>
              <div class="max-h-60 overflow-y-auto"></div>
              <button type="button" class="tg-btn-secondary mt-2 px-3 text-sm" disabled>${esc(label('move'))}</button>`;
            const box = report.querySelector('div');
            const move = report.querySelector('button');
            const chosen = new Map();
            const same = r.files.filter(f => f.state==='same');
            if (same.length) {
                const all = document.createElement('button');
                all.type = 'button';
                all.className = 'text-xs text-tg-blue py-2';
                all.textContent = label('select');
                report.insertBefore(all,box);
                all.onclick = () => {
                    const on = chosen.size !== same.length;
                    chosen.clear();
                    if (on) for (const f of same) chosen.set(f.path,f.hash);
                    box.querySelectorAll('input').forEach(el => el.checked=on);
                    move.disabled = !on;
                };
            }
            let pos = 0;
            function more() {
                for (const f of r.files.slice(pos,pos+100)) {
                    const row = document.createElement('label');
                    row.className = 'flex gap-2 text-xs py-1 break-all';
                    if (f.state === 'same') {
                        const input = document.createElement('input');
                        input.type = 'checkbox';
                        input.checked = chosen.has(f.path);
                        input.onchange = () => {
                            if (input.checked) chosen.set(f.path,f.hash);
                            else chosen.delete(f.path);
                            move.disabled = !chosen.size;
                        };
                        row.append(input);
                    }
                    row.append(label(f.state)+' · '+f.path+(f.library?' → '+f.library:''));
                    box.append(row);
                }
                pos+=100;
                if(pos<r.files.length){
                    const next=document.createElement('button');
                    next.type='button';
                    next.textContent=label('more');
                    next.onclick=()=>{next.remove();more();};
                    box.append(next);
                }
            }
            more();
            move.onclick = async () => {
                const picks = Object.fromEntries(chosen);
                if (await confirmSheet({title:label('move')+' ('+chosen.size+')', message:folder+'\n'+label('confirm'), confirmLabel:label('move'),danger:true}) && !stale()) compare(picks);
            };
        } catch(e) {
            if (!stale()) report.textContent = e.message;
        } finally {
            filters.inert = false;
            if (!stale()) button.disabled = false;
        }
    }
    $('compare').onclick = () => compare();
    return !!group;
}
