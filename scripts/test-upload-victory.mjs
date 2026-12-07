import assert from 'node:assert/strict';
import {parseHTML} from 'linkedom';
import {createUploadVictory} from '../upload-victory.ts';
const {window,document}=parseHTML('<html class="theme-materia"><body><input id="mute-sounds-checkbox"><select id="soundboard-theme"></select><button data-library-preview></button></body></html>');
Object.assign(globalThis,{window,document,Element:window.Element});
const mute=document.getElementById('mute-sounds-checkbox');
let hidden=false;
Object.defineProperty(document,'hidden',{get:()=>hidden});
let resume=()=>Promise.resolve();
const notes=[]; const contexts=[];
window.AudioContext=class {
 state='running'; currentTime=1; destination={};
 constructor(){contexts.push(this)}
 resume(){return resume()}
 close(){this.closed=true;return Promise.resolve()}
 createGain(){return {gain:{setValueAtTime(){},linearRampToValueAtTime(){}},connect(){},disconnect(){}}}
 createOscillator(){const voice={frequency:{value:0},connect(){},disconnect(){},start(time){notes.push({voice:this,time})},stop(at){if(at===undefined)this.stopped=true;else this.end=at}};return voice}
};
let stoppedOthers=0;
const victory=createUploadVictory(()=>stoppedOthers++);
const tick=()=>new Promise(setImmediate);
const change=element=>element.dispatchEvent(new window.Event('change',{bubbles:true}));
document.documentElement.classList.remove('theme-materia');
victory.prepare();victory.play();await tick();
assert.equal(contexts.length,0,'default theme never initializes fanfare audio');
document.documentElement.classList.add('theme-materia');mute.checked=true;
victory.prepare();victory.play();await tick();
assert.equal(contexts.length,0,'muted uploads never initialize audio');
mute.checked=false;victory.prepare();await tick();
assert.equal(notes.length,0,'arming audio does not play before upload succeeds');
victory.play();await tick();
assert.equal(notes.length,18);assert.equal(stoppedOthers,1);
assert.ok(notes.every(note=>note.time>=1),'notes are scheduled against the audio clock');
mute.checked=true;change(mute);
assert.ok(notes.every(note=>note.voice.stopped),'mute stops all scheduled voices');
const count=notes.length;
victory.play();await tick();assert.equal(notes.length,count,'mute also blocks success playback');
mute.checked=false;victory.prepare();hidden=true;victory.play();await tick();
assert.equal(notes.length,count,'background completion stays silent');hidden=false;
let release;
resume=()=>new Promise(resolve=>{release=resolve});
victory.prepare();victory.play();change(document.getElementById('soundboard-theme'));release();await tick();
assert.equal(notes.length,count,'changing theme cancels pending playback');
resume=()=>Promise.resolve();victory.prepare();victory.play();await tick();
document.querySelector('button').dispatchEvent(new window.Event('click',{bubbles:true}));
assert.ok(notes.every(note=>note.voice.stopped),'starting a preview cancels the fanfare');
resume=()=>Promise.reject(Error('audio blocked'));contexts[0].state='suspended';
victory.prepare();victory.play();await tick();
assert.equal(notes.length,count+18,'blocked audio does not schedule music');
window.dispatchEvent(new window.Event('pagehide'));assert.equal(contexts[0].closed,true);
window.AudioContext=class {constructor(){throw Error('unsupported')}};
assert.doesNotThrow(()=>{victory.prepare();victory.play()});await tick();
console.log('PASS: upload victory cue theme/mute gating, success timing, cancellation, preview interruption, and blocked audio');
