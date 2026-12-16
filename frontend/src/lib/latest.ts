// 预览类请求的“最新优先”守卫：用户连续点多个文件时，只让最后一次请求的结果落地。
// 后端调用本身无法中断，但旧请求完成后会被丢弃，不会覆盖新内容，也不会拖住新请求的渲染。
export function createLatest() {
  let token = 0;
  return {
    begin() {
      token += 1;
      const current = token;
      return {
        isCurrent: () => current === token,
        stale: () => current !== token,
      };
    },
  };
}
