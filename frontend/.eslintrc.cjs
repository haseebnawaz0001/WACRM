/* eslint-env node */
require('@rushstack/eslint-patch/modern-module-resolution')

module.exports = {
  root: true,
  extends: [
    'plugin:vue/vue3-essential',
    'eslint:recommended',
    '@vue/eslint-config-typescript',
    '@vue/eslint-config-prettier/skip-formatting'
  ],
  parserOptions: {
    ecmaVersion: 'latest'
  },
  ignorePatterns: ['dist/', 'node_modules/', 'playwright-report/', 'test-results/'],
  rules: {
    'vue/multi-word-component-names': 'off',
    '@typescript-eslint/no-unused-vars': ['warn', { argsIgnorePattern: '^_' }],
    '@typescript-eslint/no-explicit-any': 'off',
    'no-inner-declarations': 'off'
  },
  overrides: [
    {
      // Every word a user reads goes through t() so it can be translated
      // (review I18N-04). Symbols, punctuation and numbers are fine raw.
      files: ['src/**/*.vue'],
      // The flow preview belongs to another batch of the I18N-04 work; take
      // it off this list once its strings have moved to t() keys.
      excludedFiles: ['src/components/chatbot/flow-preview/**'],
      plugins: ['@intlify/vue-i18n'],
      rules: {
        '@intlify/vue-i18n/no-raw-text': ['error', {
          ignorePattern: '^[-–—•·:/|()+×&#*%.,…→←↻\\s\\d]+$',
          // Brand names, protocol words and key symbols read the same in
          // every language.
          ignoreText: ['WhatsApp', 'Meta', 'API', 'URL', 'ID', 'OK', 'CSV', 'JSON', 'SSO', 'IVR', 'HTTP', 'GET', 'POST', 'PUT', 'DELETE', 'PATCH', 'WA CRM', '⌘K']
        }]
      },
      settings: {
        'vue-i18n': { localeDir: './src/i18n/locales/*.json', messageSyntaxVersion: '^11.0.0' }
      }
    },
    {
      files: ['*.cjs', 'postcss.config.cjs', 'tailwind.config.cjs'],
      env: {
        node: true,
        commonjs: true
      }
    }
  ]
}
