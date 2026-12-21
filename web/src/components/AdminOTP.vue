<script setup lang="ts">
import { onMounted, onUnmounted, ref } from 'vue';
import { adminName, finishOTP } from '../api/client';

defineProps<{ target: string }>();
const dialog = ref<HTMLDialogElement>();
const code = ref('');
let timeout: number | undefined;
function cancel() {
  code.value = '';
  finishOTP();
}
function submit() {
  if (!/^[0-9]{6}$/.test(code.value)) return;
  finishOTP(code.value);
  code.value = '';
}

onMounted(() => {
  dialog.value?.showModal();
  window.addEventListener('pagehide', cancel);
  timeout = window.setTimeout(cancel, 120_000);
});
onUnmounted(() => {
  window.clearTimeout(timeout);
  window.removeEventListener('pagehide', cancel);
  code.value = '';
});
</script>

<template>
  <dialog ref="dialog" class="modal-panel confirm-dialog" aria-labelledby="otp-title" @cancel.prevent="cancel">
    <form class="form-panel" @submit.prevent="submit">
      <h2 id="otp-title">二次验证</h2>
      <div>{{ adminName }} · <code>{{ target }}</code></div>
      <p>每个动态验证码只能使用一次。刚提交过操作时请等待下一枚验证码。</p>
      <label>动态验证码
        <input v-model="code" autofocus type="password" inputmode="numeric" autocomplete="one-time-code"
               maxlength="6" pattern="[0-9]{6}" required />
      </label>
      <div class="button-row">
        <button class="primary-button" type="submit" :disabled="!/^[0-9]{6}$/.test(code)">验证并提交</button>
        <button class="secondary-button" type="button" @click="cancel">取消</button>
      </div>
    </form>
  </dialog>
</template>

<style scoped>
dialog::backdrop { background: rgb(15 33 38 / 38%); }
code { overflow-wrap: anywhere; }
</style>
