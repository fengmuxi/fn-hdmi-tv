# -*- coding: utf-8 -*-
"""从 hdmi-tv 二进制提取复原素材：面板HTML、字符串表、JSON tag、函数表。"""
import re, sys, os, json

BIN = r'e:\86187\Desktop\SpringAi\fn-hdmi-tv\_fpk_work\bin\hdmi-tv'
OUT = r'e:\86187\Desktop\SpringAi\fn-hdmi-tv\_fpk_work\extracted'
os.makedirs(OUT, exist_ok=True)

data = open(BIN, 'rb').read()
text = data.decode('utf-8', errors='ignore')

# 1. 函数名表（NUL/| 分隔的 fnos-hdmi/... 段）
funcs = set()
for m in re.finditer(rb'fnos-hdmi/[A-Za-z0-9_./\*\(\)\[\]-]+', data):
    pass  # 单段可能截断，用可打印段切分
i = 0
n = len(data)
while i < n:
    c = data[i]
    if 32 <= c < 127:
        s = i
        while i < n and 32 <= data[i] < 127:
            i += 1
        seg = data[s:i].decode('ascii')
        if 'fnos-hdmi/' in seg:
            for tok in seg.split('|'):
                if re.match(r'^fnos-hdmi/[\w./\*\(\)\[\]-]+$', tok):
                    funcs.add(tok)
    else:
        i += 1
with open(os.path.join(OUT, 'funcs.txt'), 'w', encoding='utf-8') as f:
    for x in sorted(funcs):
        f.write(x + '\n')
print('funcs:', len(funcs))

# 2. 面板 HTML：从 <!DOCTYPE 或 <html 到 </html>
m = re.search(r'<!DOCTYPE html>.*?</html>', text, re.S)
if not m:
    m = re.search(r'<html[\s>].*?</html>', text, re.S)
if m:
    html = m.group(0)
    open(os.path.join(OUT, 'panel.html'), 'w', encoding='utf-8').write(html)
    print('panel.html:', len(html))
else:
    print('panel NOT found')

# 3. JSON tags
tags = sorted(set(re.findall(r'json:"([a-zA-Z0-9_,-]+)"', text)))
open(os.path.join(OUT, 'jsontags.txt'), 'w', encoding='utf-8').write('\n'.join(tags))
print('jsontags:', len(tags))

# 4. 结构体字段引用（type:.* 附近）与类型名
types = sorted(set(re.findall(r'\*?session\.[a-zA-Z]+|\*?audio\.[a-zA-Z]+|\*?config\.[a-zA-Z]+', text)))
open(os.path.join(OUT, 'types.txt'), 'w', encoding='utf-8').write('\n'.join(types))
print('types:', len(types))

# 5. 全部可打印字符串（>=5），按长度排序去重，供查询
strs = set()
for m in re.finditer(rb'[\x20-\x7e]{5,}', data):
    strs.add(m.group(0).decode('ascii'))
# 中文字符串（UTF-8 连续 CJK）
for m in re.finditer(rb'(?:[\x20-\x7e]|[\xe4-\xe9][\x80-\xbf]{2}|[\xc2-\xdf][\x80-\xbf]){6,}', data):
    try:
        s = m.group(0).decode('utf-8')
        if re.search(r'[一-鿿]', s):
            strs.add(s)
    except Exception:
        pass
with open(os.path.join(OUT, 'strings.txt'), 'w', encoding='utf-8') as f:
    for x in sorted(strs, key=len):
        f.write(x + '\n')
print('strings:', len(strs))

# 6. 二进制中出现的 go 字符串字面量里带 %s/%v 的日志模板
logs = sorted({s for s in strs if ('%v' in s or '%s' in s or '%w' in s) and len(s) < 120})
open(os.path.join(OUT, 'logfmt.txt'), 'w', encoding='utf-8').write('\n'.join(logs))
print('logfmt:', len(logs))
