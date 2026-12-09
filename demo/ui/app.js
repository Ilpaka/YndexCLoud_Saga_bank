const $ = id => document.getElementById(id);
const labels = {reserve:'Резервируем заказ', debit:'Банк обрабатывает', release:'Снимаем резерв', cancel:'Возврат к API', complete:'Платёж завершён', compensated:'Платёж отменён'};
const actors = {api:'API', shop:'МАГАЗИН', bank:'БАНК'};
const terminal = step => step === 'complete' || step === 'compensated';
const rub = kopecks => (kopecks/100).toLocaleString('ru-RU',{style:'currency',currency:'RUB'});
let current, activeId, view = 'timeline', generation = 0, pendingRequest, sending = false;
function el(tag, cls, text) {
  const node=document.createElement(tag);node.className=cls;node.textContent=text;return node;
}
function render(){
  const step=current?.step;
  $('status').textContent=labels[step] || 'Ожидает запуска';
  $('status').className='pill '+(step==='complete'?'ok':['release','cancel','compensated'].includes(step)?'warn':'');
  $('submit').disabled=sending || Boolean(step && !terminal(step));
  const states={reserve:['done','live',''],debit:['done','done','live'],release:['done','undo','fail'],cancel:['undo','undo','fail'],compensated:['undo','undo','fail'],complete:['done','done','done']};
  document.querySelectorAll('.node').forEach((n,i)=>n.className='node '+(states[step]?.[i] || ''));
  document.querySelectorAll('.wire').forEach((w,i)=>{
    const forward=(step==='reserve'&&i===0)||(step==='debit'&&i===1);
    const reverse=(step==='release'&&i===1)||(step==='cancel'&&i===0);
    w.className='wire '+(forward?'forward':reverse?'reverse':'');
  });
  const events=current?.events || [];
  $('count').textContent=events.length;
  $('traceId').textContent=current?'#'+current.id.slice(0,8)+' · '+rub(current.amount):'—';
  $('traceId').title=activeId || '';
  $('timelineTab').setAttribute('aria-pressed',String(view==='timeline'));
  $('logsTab').setAttribute('aria-pressed',String(view==='logs'));
  const box=$('events');box.replaceChildren();
  if(!events.length){box.append(el('div','empty',view==='logs'?'Здесь появятся логи выбранного платежа.':'Проведи транзакцию, чтобы увидеть её путь.'));return;}
  for(const ev of events){
    const row=el('div',(view==='logs'?'logline ':'event ')+ev.kind,'');
    const t=new Date(ev.at);
    row.append(el('span','clock',view==='logs'?t.toLocaleTimeString('ru-RU')+'.'+String(t.getMilliseconds()).padStart(3,'0'):'+'+((t-new Date(current.created))/1000).toFixed(1)+' с'));
    row.append(el('span','badge',view==='logs'?ev.kind.toUpperCase():actors[ev.service]));
    row.append(el('span','',view==='logs'?'['+ev.service+'] '+ev.message:ev.message));box.append(row);
  }
}
async function request(path,opts){const res=await fetch(path,{cache:'no-store',...opts});if(!res.ok)throw Error(res.status===409?'Конфликт ключа платежа':'Сервис временно недоступен');return res.json()}
async function select(id){
  const token=++generation;activeId=id;localStorage.setItem('saga.last',id);
  for(;token===generation;){
    try{
      const res=await fetch('/api/payments/'+id,{cache:'no-store'});if(token!==generation)return;
      if(res.status===404){current=null;localStorage.removeItem('saga.last');activeId=null;render();return;}
      if(!res.ok)throw Error();const p=await res.json();if(token!==generation)return;
      current=p;$('error').textContent='';render();if(terminal(p.step))return;
    }catch{if(token!==generation)return;$('error').textContent='Обновление трассы задерживается. Переподключение…'}
    await new Promise(resolve=>setTimeout(resolve,450));
  }
}
$('form').onsubmit=async e=>{
  e.preventDefault();if(sending || current && !terminal(current.step))return;
  const raw=$('amount').value.trim().replace(',','.');
  if(!/^\d{1,7}(\.\d{1,2})?$/.test(raw)){ $('error').textContent='Укажи рубли и до двух знаков после запятой.';return;}
  const amount=Math.round(Number(raw)*100),mode=$('mode').value;
  if(amount<1||amount>100000000){$('error').textContent='Введи сумму от 0,01 до 1 000 000 ₽.';return;}
  if(!pendingRequest || pendingRequest.amount!==amount || pendingRequest.mode!==mode){pendingRequest={id:crypto.randomUUID(),amount,mode};}
  sending=true;render();$('error').textContent='';
  try{const o=await request('/api/payments',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify(pendingRequest)});pendingRequest=null;current={...o,step:'reserve'};select(o.id)}
  catch(e){$('error').textContent=e.message+'. Можно повторить запрос.'}
  finally{sending=false;render()}
};
$('timelineTab').onclick=()=>{view='timeline';render()};$('logsTab').onclick=()=>{view='logs';render()};
$('historyBtn').onclick=async()=>{
  $('history').showModal();const box=$('historyList');box.replaceChildren(el('div','empty','Загружаем…'));
  try{const list=await request('/api/payments');box.replaceChildren();if(!list.length)box.append(el('div','empty','Платежей пока нет.'));
    for(const p of list){const b=el('button','past','');b.append(el('code','','#'+p.id.slice(0,8)),el('strong','',rub(p.amount)),el('span','',labels[p.step]));b.onclick=()=>{$('history').close();select(p.id)};box.append(b)}
  }catch{box.replaceChildren(el('div','empty','Не удалось получить историю.'))}
};
$('close').onclick=()=>$('history').close();
render();const saved=localStorage.getItem('saga.last');if(saved)select(saved);
