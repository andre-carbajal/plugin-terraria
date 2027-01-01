package terraria

import (
	"encoding/json"

	sdk "github.com/andre-carbajal/naviserver-plugin-sdk"
)

func defaultDraftConfigJSON() string {
	props := Manifest().Types[0].Configuration.Properties
	defaults := make(map[string]any, len(props))
	for k, schema := range props {
		if k == keyPort {
			continue
		}
		if schema.Default != nil {
			defaults[k] = schema.Default
		}
	}
	encoded, err := json.Marshal(defaults)
	if err != nil {
		panic(err)
	}
	return string(encoded)
}

func renderCreationHTML(title string) []byte {
	return sdk.RenderCreateHTML(sdk.CreatePageSpec{
		Title: title,
		BodyHTML: `<form id="form">
<label>Server name<input id="name" required minlength="3" maxlength="100"></label>
<label>Terraria version<select id="version" required disabled></select></label>
<section>
<label>World name<input id="worldname" required minlength="1" maxlength="64" value="TerrariaWorld"></label>
<label>World size<select id="autocreate">
<option value="1">Small</option>
<option value="2" selected>Medium</option>
<option value="3">Large</option>
</select></label>
<label>Difficulty<select id="difficulty">
<option value="0" selected>Classic</option>
<option value="1">Expert</option>
<option value="2">Master</option>
<option value="3">Journey</option>
</select></label>
<label>World evil<select id="worldevil">
<option value="random" selected>Random</option>
<option value="corrupt">Corrupt</option>
<option value="crimson">Crimson</option>
</select></label>
<label>Max players<input id="maxplayers" type="number" min="1" max="255" value="8"></label>
<label>Level seed<input id="seed" maxlength="128" placeholder="Leave blank for random"></label>
</section>
<div id="status" role="status">Waiting for NaviServer…</div></form>`,
		ScriptJS: `const el=id=>document.getElementById(id),B=window.NaviCreateBridge,defaultConfiguration=` + defaultDraftConfigJSON() + `;let generation=0,current=false,versions=[];
function setStatus(text){B.setStatus(el('status'),text);}
function sanitizeInt(raw,min,max,fallback){const n=Number(raw);if(!Number.isInteger(n)||n<min||n>max)return fallback;return n;}
function draft(){
const worldname=el('worldname').value.trim();
const maxplayers=sanitizeInt(el('maxplayers').value,1,255,8);
const autocreate=sanitizeInt(el('autocreate').value,1,3,2);
const difficulty=sanitizeInt(el('difficulty').value,0,3,0);
const worldevil=el('worldevil').value;
const configuration={...defaultConfiguration,worldname:worldname||'TerrariaWorld',autocreate,difficulty,worldevil,maxplayers,seed:el('seed').value.trim()};
const version=el('version').value;
const validWorld=worldname.length>=1&&worldname.length<=64&&!/[/\\\0]/.test(worldname)&&worldname!=='.'&&worldname!=='..';
const valid=current&&versions.includes(version)&&validWorld&&el('form').checkValidity()&&el('name').value.trim().length>=3;
B.draft(valid,{name:el('name').value.trim(),version,configuration});
}
function transient(error){const message=String(error?.message||error).toLowerCase(),http=message.match(/(?:provider\s+)?http\s+(\d{3})/);if(http){const status=Number(http[1]);return status===408||status===425||status===429||status>=500;}if(/no compatible|unsupported|invalid/.test(message))return false;return /timed out|timeout|temporar|unavailable|offline|network|fetch|connection|provider|extension operation failed|operation unavailable or not authorized/.test(message);}
async function refresh(){const ticket=++generation,previous=el('version').value;current=false;versions=[];el('version').disabled=true;B.choices(el('version'),[],previous);draft();setStatus('Loading Terraria versions…');for(let attempt=0;attempt<3;attempt++){try{const data=await B.rpc('create.options',{}),available=Array.isArray(data?.versions)?data.versions:[];if(ticket!==generation)return;versions=available;B.choices(el('version'),available,previous);current=available.includes(el('version').value);el('version').disabled=!available.length;setStatus(current?'':'No compatible Terraria versions are currently offered.');draft();return;}catch(error){if(ticket!==generation)return;if(attempt<2&&transient(error)){setStatus(` + "`Terraria version provider unavailable; retrying automatically (${attempt+1}/2)…`" + `);await new Promise(resolve=>setTimeout(resolve,attempt===0?500:1500));if(ticket!==generation)return;continue;}current=false;versions=[];B.choices(el('version'),[],previous);el('version').disabled=true;setStatus(error.message||'Unable to load Terraria versions. Reload the page to try again.');draft();return;}}}
B.connect({form:el('form'),onReady:refresh});
el('form').addEventListener('submit',event=>event.preventDefault());el('form').addEventListener('input',draft);el('version').addEventListener('change',draft);el('autocreate').addEventListener('change',draft);el('difficulty').addEventListener('change',draft);el('worldevil').addEventListener('change',draft);`,
	})
}

var (
	CreationHTMLPC     = renderCreationHTML("Terraria PC setup")
	CreationHTMLMobile = renderCreationHTML("Terraria Mobile setup")
)
