import { useEffect } from 'react';

type Edge = 'n-resize' | 's-resize' | 'e-resize' | 'w-resize' | 'ne-resize' | 'nw-resize' | 'se-resize' | 'sw-resize';

declare global {
  interface Window {
    WailsInvoke?: (message: string) => void;
    wails?: { flags?: { resizeEdge?: Edge; enableResize?: boolean; borderThickness?: number } };
  }
}

// 无边框窗口的边缘拖拽：Wails 自带判定只看窗口最外 6px，
// 且要求鼠标事件落在 html 上；页面内容铺满后，左右边缘被侧栏/主区吃掉，
// 于是只有上下还能拉。这里在四边铺透明抓取带，直接向原生层发 resize 消息。
const STRIP = 6;

function startResize(edge: Edge) {
  const invoke = window.WailsInvoke ?? (window.runtime as unknown as { WailsInvoke?: (m: string) => void })?.WailsInvoke;
  if (typeof invoke === 'function') {
    invoke(`resize:${edge}`);
    return true;
  }
  return false;
}

const EDGES: { edge: Edge; style: React.CSSProperties }[] = [
  { edge: 'n-resize', style: { top: 0, left: STRIP, right: STRIP, height: STRIP, cursor: 'n-resize' } },
  { edge: 's-resize', style: { bottom: 0, left: STRIP, right: STRIP, height: STRIP, cursor: 's-resize' } },
  { edge: 'w-resize', style: { top: STRIP, bottom: STRIP, left: 0, width: STRIP, cursor: 'w-resize' } },
  { edge: 'e-resize', style: { top: STRIP, bottom: STRIP, right: 0, width: STRIP, cursor: 'e-resize' } },
  { edge: 'nw-resize', style: { top: 0, left: 0, width: STRIP, height: STRIP, cursor: 'nw-resize' } },
  { edge: 'ne-resize', style: { top: 0, right: 0, width: STRIP, height: STRIP, cursor: 'ne-resize' } },
  { edge: 'sw-resize', style: { bottom: 0, left: 0, width: STRIP, height: STRIP, cursor: 'sw-resize' } },
  { edge: 'se-resize', style: { bottom: 0, right: 0, width: STRIP, height: STRIP, cursor: 'se-resize' } },
];

export function WindowResizeEdges() {
  useEffect(() => {
    // 让 Wails 自己的边缘命中判定也稍微宽松一点，光标提示更自然。
    if (window.wails?.flags) window.wails.flags.borderThickness = Math.max(window.wails.flags.borderThickness ?? 0, 5);
  }, []);

  return (
    <div className="pointer-events-none fixed inset-0 z-[200]">
      {EDGES.map(({ edge, style }) => (
        <div
          key={edge}
          className="pointer-events-auto absolute"
          style={style}
          onPointerDown={(event) => {
            if (event.button !== 0) return;
            if (startResize(edge)) event.preventDefault();
          }}
        />
      ))}
    </div>
  );
}
