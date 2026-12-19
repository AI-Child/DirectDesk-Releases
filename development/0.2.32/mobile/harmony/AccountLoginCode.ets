const activationPage: string = 'https://login.netbird.io/activate?user_code=';

export function accountDeviceCode(scanned: string): string {
  if (!scanned.startsWith(activationPage) || scanned.length > activationPage.length + 20) {
    return '';
  }
  const code: string = scanned.substring(activationPage.length);
  if (code.length < 4 || /[^A-Z0-9-]/.test(code) || !/^[A-Z0-9]+(-[A-Z0-9]+)*$/.test(code)) {
    return '';
  }
  return code;
}

export function verificationPage(code: string): string {
  return activationPage + encodeURIComponent(code);
}
